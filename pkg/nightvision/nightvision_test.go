package nightvision

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

const (
	dark   = darkThreshold / 2
	bright = brightThreshold * 2
)

type harness struct {
	t         *testing.T
	n         *NightVision
	now       time.Time
	recording bool
}

// setupTest starts night vision in night mode with temp files in place of the LED devices
func setupTest(t *testing.T) *harness {
	t.Helper()

	origLights, origFilter := lightsPath, filterPath
	t.Cleanup(func() { lightsPath, filterPath = origLights, origFilter })
	lightsPath = filepath.Join(t.TempDir(), "ir-led")
	filterPath = filepath.Join(t.TempDir(), "ir-cut")

	h := &harness{t: t, n: &NightVision{}, now: time.Now()}
	h.n.set(stateNight, h.now)
	return h
}

// check runs the given number of checks, spaced so that the brightness has always settled
func (h *harness) check(count int, lux float64) {
	for range count {
		h.wait(brightnessSettleDuration)
		h.n.update(lux, h.recording, h.now)
	}
}

func (h *harness) wait(duration time.Duration) {
	h.now = h.now.Add(duration)
}

func (h *harness) expect(s state, lights, filter string) {
	h.t.Helper()

	gotLights, _ := os.ReadFile(lightsPath)
	gotFilter, _ := os.ReadFile(filterPath)
	if h.n.state != s || string(gotLights) != lights || string(gotFilter) != filter {
		h.t.Errorf("state = %s, lights = %s, filter = %s, want %s, %s, %s", h.n.state, gotLights, gotFilter, s, lights, filter)
	}
}

func TestNightVision_SwitchesToDayAfterBrightProbe(t *testing.T) {
	h := setupTest(t)
	h.expect(stateNight, "1", "0")

	h.check(requiredChecks, bright)
	h.expect(stateProbing, "0", "1")

	// Ignored, the brightness is still settling
	h.n.update(bright, false, h.now.Add(brightnessSettleDuration-1))
	h.expect(stateProbing, "0", "1")

	h.check(1, bright)
	h.expect(stateDay, "0", "1")
}

func TestNightVision_SwitchesToNightWhenDark(t *testing.T) {
	h := setupTest(t)
	h.n.set(stateDay, h.now)

	// A dark streak that gets interrupted has to start over
	h.check(requiredChecks-1, dark)
	h.check(1, bright)
	h.check(requiredChecks-1, dark)
	h.expect(stateDay, "0", "1")

	h.check(1, dark)
	h.expect(stateNight, "1", "0")
}

func TestNightVision_FailedProbeBacksOff(t *testing.T) {
	h := setupTest(t)

	// Bright with the IR lights on, dark without them
	h.check(requiredChecks, bright)
	h.check(1, dark)
	h.expect(stateNight, "1", "0")

	// Brighter than with just the IR lights, but only probed after the delay
	h.check(requiredChecks, 2*bright)
	h.expect(stateNight, "1", "0")
	h.wait(minProbeDelay)
	h.check(1, 2*bright)
	h.expect(stateProbing, "0", "1")

	h.check(1, dark)
	if h.n.probeDelay != 2*minProbeDelay {
		t.Errorf("probeDelay = %v, want %v", h.n.probeDelay, 2*minProbeDelay)
	}

	// No further probes without more light
	h.wait(maxProbeDelay)
	h.check(requiredChecks, 2*bright)
	h.expect(stateNight, "1", "0")
}

func TestNightVision_StrongIRLightsNeedMoreLight(t *testing.T) {
	h := setupTest(t)
	const reflected = 20 * bright

	// The IR lights reflected by something close
	h.check(requiredChecks, reflected)
	h.check(1, dark)
	h.expect(stateNight, "1", "0")

	// A rise within their jitter isn't probed
	h.wait(maxProbeDelay)
	h.check(requiredChecks, reflected+bright)
	h.expect(stateNight, "1", "0")

	h.check(requiredChecks, 2*reflected)
	h.expect(stateProbing, "0", "1")
}

func TestNightVision_LuxDeltaFollowsDrop(t *testing.T) {
	h := setupTest(t)

	// Infrared-heavy light that is bright in night mode but dark in day mode
	h.check(requiredChecks, 4*bright)
	h.check(1, dark)
	h.expect(stateNight, "1", "0")

	// Once the infrared-heavy light is off, less light is enough to probe again
	h.wait(maxProbeDelay)
	h.check(requiredChecks, bright)
	h.expect(stateNight, "1", "0")
	h.check(requiredChecks, 2*bright)
	h.expect(stateProbing, "0", "1")
}

func TestNightVision_DayDurationSetsProbeDelay(t *testing.T) {
	h := setupTest(t)
	h.n.probeDelay = maxProbeDelay - time.Second

	// A short day backs off, capped at the maximum
	h.n.set(stateDay, h.now)
	h.check(requiredChecks, dark)
	if h.n.probeDelay != maxProbeDelay {
		t.Errorf("probeDelay after a short day = %v, want %v", h.n.probeDelay, maxProbeDelay)
	}

	// A long day resets it
	h.n.set(stateDay, h.now)
	h.wait(maxProbeDelay)
	h.check(requiredChecks, dark)
	if h.n.probeDelay != minProbeDelay {
		t.Errorf("probeDelay after a long day = %v, want %v", h.n.probeDelay, minProbeDelay)
	}
}

func TestNightVision_NoProbeWhileRecording(t *testing.T) {
	h := setupTest(t)

	h.recording = true
	h.check(2*requiredChecks, bright)
	h.expect(stateNight, "1", "0")

	// Checks from during the recording don't count
	h.recording = false
	h.check(requiredChecks-1, bright)
	h.expect(stateNight, "1", "0")
	h.check(1, bright)
	h.expect(stateProbing, "0", "1")
}

func TestInit_WithoutHardwareStaysDisabled(t *testing.T) {
	origLights := lightsPath
	t.Cleanup(func() {
		lightsPath = origLights
		instance, once = nil, sync.Once{}
	})
	lightsPath = filepath.Join(t.TempDir(), "missing")

	if Init() == nil {
		t.Fatal("Init() should fail without IR hardware")
	}
	Get().Check() // Would panic if it wasn't skipped, as the recorder is not initialized
	if Get().IsBrightnessSettling() {
		t.Error("IsBrightnessSettling() should be false without IR hardware")
	}
}
