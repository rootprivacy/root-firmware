package notifications

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	rootproto "github.com/rootprivacy/root-e2ee-protocol/go-server"

	"root-firmware/pkg/config"
	"root-firmware/pkg/devices"
	"root-firmware/pkg/testutil"
)

type relayRequest struct {
	path          string
	body          string
	clientAddress string
}

type fakeRelay struct {
	server    *httptest.Server
	requests  chan relayRequest // Received while not offline
	offline   atomic.Bool
	responses sync.Mutex // Lock to keep received requests in flight
}

func (relay *fakeRelay) handle(w http.ResponseWriter, r *http.Request) {
	if relay.offline.Load() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	body, _ := io.ReadAll(r.Body)
	relay.requests <- relayRequest{path: r.URL.Path, body: string(body), clientAddress: r.RemoteAddr}

	relay.responses.Lock()
	defer relay.responses.Unlock()
	w.Write([]byte(`{"url":"https://relay/preview"}`))
}

func (relay *fakeRelay) nextRequest(t *testing.T) relayRequest {
	t.Helper()
	select {
	case request := <-relay.requests:
		return request
	case <-time.After(5 * time.Second):
		t.Fatal("relay received no request")
		return relayRequest{}
	}
}

func (relay *fakeRelay) expectRequest(t *testing.T, want string) {
	t.Helper()
	if request := relay.nextRequest(t); !strings.Contains(request.body, want) {
		t.Errorf("request = %s, want it to contain %s", request.body, want)
	}
}

func (relay *fakeRelay) expectNoRequest(t *testing.T) {
	t.Helper()
	select {
	case request := <-relay.requests:
		t.Errorf("unexpected request: %s", request.body)
	case <-time.After(200 * time.Millisecond):
	}
}

func setupTest(t *testing.T) *fakeRelay {
	t.Helper()
	t.Cleanup(testutil.SetupTempGlobals(t))
	config.ResetForTesting()
	devices.ResetForTesting()
	ResetForTesting()
	if err := config.Init(); err != nil {
		t.Fatalf("config.Init() error = %v", err)
	}
	devices.Init()
	Init()

	relay := &fakeRelay{requests: make(chan relayRequest, 10)}
	relay.server = httptest.NewUnstartedServer(http.HandlerFunc(relay.handle))
	relay.server.EnableHTTP2 = true // Like the real relay
	relay.server.StartTLS()
	t.Cleanup(relay.server.Close)

	trustedCertificates := relay.server.Client().Transport.(*http.Transport).TLSClientConfig
	httpClient.Transport.(*http.Transport).TLSClientConfig = trustedCertificates
	config.Get().SetKey("relayDomain", strings.TrimPrefix(relay.server.URL, "https://"))
	return relay
}

// addDevice pairs a device with notifications enabled and returns its private key
func addDevice(t *testing.T, id, token string) []byte {
	t.Helper()
	keypair, err := rootproto.GenerateKeypairP256()
	if err != nil {
		t.Fatal(err)
	}
	if err := devices.Get().Add(id, "Phone", keypair.PublicKey, rootproto.KeyTypeP256); err != nil {
		t.Fatal(err)
	}
	if err := Get().Enable(id, token); err != nil {
		t.Fatal(err)
	}
	return keypair.PrivateKey
}

func addMaxDevices(t *testing.T) {
	t.Helper()
	for i := range MaxNotificationDevices {
		addDevice(t, fmt.Sprintf("device-%d", i+1), "token")
	}
}

// waitUntilIdle waits until no queued notification is in flight
func waitUntilIdle(t *testing.T) {
	t.Helper()
	waitUntil(t, func() bool {
		for _, p := range Get().queue {
			if p.sending {
				return false
			}
		}
		return true
	})
}

// waitUntil waits until the condition holds, which is checked with the lock held
func waitUntil(t *testing.T, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		Get().mu.Lock()
		done := condition()
		Get().mu.Unlock()
		if done {
			return
		}
	}
	t.Fatal("notifications are still in flight")
}

func send(t *testing.T, notification Notification, devices []devices.Device) {
	t.Helper()
	Get().Send(notification, devices)
	waitUntilIdle(t)
}

func sendEvent(t *testing.T, eventID string) {
	t.Helper()
	send(t, Notification{Title: "person detected", EventID: eventID}, devices.Get().GetAll())
}

func TestEnable_UnpairedDevice(t *testing.T) {
	setupTest(t)

	if err := Get().Enable("unpaired-device", "token"); err == nil {
		t.Error("Enable() should error for unpaired device")
	}
}

func TestEnable_ReplacesExisting(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-old")
	Get().Enable("device-1", "token-new")

	sendEvent(t, "event-1")

	relay.expectRequest(t, "token-new")
}

func TestEnable_MaxDevicesLimit(t *testing.T) {
	setupTest(t)
	addMaxDevices(t)
	devices.Get().Add("device-extra", "Phone", []byte("key"), rootproto.KeyTypeP256)

	if err := Get().Enable("device-extra", "token"); err == nil {
		t.Error("Enable() should error when max devices reached")
	}
}

func TestEnable_ReplacesTokenAtMaxDevices(t *testing.T) {
	setupTest(t)
	addMaxDevices(t)

	if err := Get().Enable("device-1", "token-new"); err != nil {
		t.Errorf("Enable() error = %v for already enabled device", err)
	}
}

func TestEnable_UpdatesTokenOfPendingNotification(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-old")

	relay.offline.Store(true)
	sendEvent(t, "event-1")
	Get().Enable("device-1", "token-new")
	relay.offline.Store(false)
	Get().SendPending()
	waitUntilIdle(t)

	relay.expectRequest(t, "token-new")
}

func TestDisable_OnlyRemovesTarget(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")
	addDevice(t, "device-2", "token-2")

	Get().Disable("device-1")
	sendEvent(t, "event-1")

	relay.expectRequest(t, "token-2")
	relay.expectNoRequest(t)
}

func TestDisable_DropsPendingNotification(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")

	relay.offline.Store(true)
	sendEvent(t, "event-1")
	Get().Disable("device-1")
	Get().Enable("device-1", "token-1")
	relay.offline.Store(false)
	Get().SendPending()
	waitUntilIdle(t)

	relay.expectNoRequest(t)
}

func TestIsEnabled(t *testing.T) {
	setupTest(t)
	addDevice(t, "device-1", "token-1")

	if !Get().IsEnabled("device-1") {
		t.Error("IsEnabled() = false after Enable()")
	}
	Get().Disable("device-1")
	if Get().IsEnabled("device-1") {
		t.Error("IsEnabled() = true after Disable()")
	}
}

func TestCooldownMinutes(t *testing.T) {
	setupTest(t)

	if err := Get().SetCooldownMinutes(-1); err == nil {
		t.Error("SetCooldownMinutes(-1) should error")
	}
	if err := Get().SetCooldownMinutes(31); err == nil {
		t.Error("SetCooldownMinutes(31) should error")
	}
}

func TestSend_CooldownSuppressesEvents(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")
	Get().SetCooldownMinutes(30)

	sendEvent(t, "event-1")
	sendEvent(t, "event-2")

	relay.expectRequest(t, "event-1")
	relay.expectNoRequest(t)
}

func TestSend_ResumesAfterCooldown(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")
	Get().SetCooldownMinutes(10)

	Get().lastEventAt = time.Now().Add(-10 * time.Minute)
	sendEvent(t, "event-1")

	relay.expectRequest(t, "event-1")
}

func TestSend_CooldownOnlyAffectsEvents(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")
	Get().SetCooldownMinutes(30)

	send(t, Notification{Title: "New device paired"}, devices.Get().GetAll())
	sendEvent(t, "event-1")
	send(t, Notification{Title: "New device paired"}, devices.Get().GetAll())

	relay.expectRequest(t, "NEW DEVICE PAIRED")
	relay.expectRequest(t, "event-1")
	relay.expectRequest(t, "NEW DEVICE PAIRED")
}

func TestSend_ReachesAllGivenDevices(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")
	addDevice(t, "device-2", "token-2")
	addDevice(t, "device-3", "token-3")

	send(t, Notification{Title: "New device paired"}, devices.Get().GetAll()[1:]) // Devices 2 and 3

	bodies := relay.nextRequest(t).body + relay.nextRequest(t).body
	if !strings.Contains(bodies, "token-2") || !strings.Contains(bodies, "token-3") {
		t.Errorf("requests = %s, want token-2 and token-3", bodies)
	}
	relay.expectNoRequest(t)
}

func TestSend_ReachesRemovedDevice(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")

	device, _ := devices.Get().GetByID("device-1")
	devices.Get().Remove("device-1", "device-2")
	Get().Send(Notification{Title: "No longer paired"}, []devices.Device{*device})
	Get().Disable("device-1")

	relay.expectRequest(t, "token-1")
}

func TestSend_ShowsTitleAndProductAlias(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")
	devices.Get().SetProductAlias("device-1", "Front door")

	send(t, Notification{Title: "New device paired"}, devices.Get().GetAll())

	request := relay.nextRequest(t)
	productID, _ := config.Get().GetKey("id")
	androidContent := fmt.Sprintf(`"data":{"body":"Front door","productId":"%s","title":"NEW DEVICE PAIRED"}`, productID)
	if !strings.Contains(request.body, androidContent) {
		t.Errorf("request = %s, want it to contain %s", request.body, androidContent)
	}
	iosContent := `"alert":{"body":"Front door","title":"NEW DEVICE PAIRED"}`
	if !strings.Contains(request.body, iosContent) {
		t.Errorf("request = %s, want it to contain %s", request.body, iosContent)
	}
}

func TestSend_IncludesOnlyRequestedFlags(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")

	send(t, Notification{Title: "Flags", AtHomeDetection: true, OpenProduct: true}, devices.Get().GetAll())
	request := relay.nextRequest(t)
	for _, flag := range []string{`"atHomeDetection":"true"`, `"openProduct":"true"`} {
		if !strings.Contains(request.body, flag) {
			t.Errorf("request = %s, want it to contain %s", request.body, flag)
		}
	}

	send(t, Notification{Title: "No flags"}, devices.Get().GetAll())
	request = relay.nextRequest(t)
	for _, flag := range []string{"atHomeDetection", "openProduct"} {
		if strings.Contains(request.body, flag) {
			t.Errorf("request = %s, must not contain %s", request.body, flag)
		}
	}
}

func TestSend_UploadsAndLinksEncryptedPreview(t *testing.T) {
	relay := setupTest(t)
	devicePrivateKey := addDevice(t, "device-1", "token-1")

	send(t, Notification{EventID: "event-1", Preview: []byte("preview")}, devices.Get().GetAll())

	// The preview is uploaded first, encrypted for the device
	upload := relay.nextRequest(t)
	if upload.path != uploadPreviewEndpoint {
		t.Fatalf("first request went to %s, want %s", upload.path, uploadPreviewEndpoint)
	}
	productPublicKey, _ := config.Get().GetProductPublicKeyP256()
	session, err := rootproto.DeriveSessionP256(devicePrivateKey, productPublicKey)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := session.Decrypt([]byte(upload.body), nil)
	if err != nil || string(preview) != "preview" {
		t.Errorf("decrypted preview = %q (error = %v), want %q", preview, err, "preview")
	}

	// The notification then links to it
	relay.expectRequest(t, `"imageEncrypted":"true","imageUrl":"https://relay/preview"`)
}

func TestSend_DeliversWithoutPreviewIfItFails(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")
	devices.Get().RenewKey("device-1", []byte("invalid"), rootproto.KeyTypeP256)

	send(t, Notification{EventID: "event-1", Preview: []byte("preview")}, devices.Get().GetAll())

	if request := relay.nextRequest(t); request.path != sendEndpoint {
		t.Errorf("request went to %s, want %s", request.path, sendEndpoint)
	}
}

func TestSend_UsesNewConnection(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")

	sendEvent(t, "event-1")
	sendEvent(t, "event-2")

	first, second := relay.nextRequest(t), relay.nextRequest(t)
	if first.clientAddress == second.clientAddress {
		t.Error("second notification reused the connection of the first")
	}
}

func TestSend_KeepsNewerNotificationIfOlderSucceeds(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")

	relay.responses.Lock()
	Get().Send(Notification{EventID: "event-older"}, devices.Get().GetAll())
	relay.nextRequest(t)
	older := Get().queue["device-1"]
	relay.offline.Store(true)
	sendEvent(t, "event-newer")
	relay.responses.Unlock()
	waitUntil(t, func() bool { return !older.sending })

	relay.offline.Store(false)
	Get().SendPending()
	waitUntilIdle(t)

	relay.expectRequest(t, "event-newer")
}

func TestSendPending_DeliversOnlyMostRecent(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")

	relay.offline.Store(true)
	sendEvent(t, "event-older")
	sendEvent(t, "event-newer")
	relay.offline.Store(false)
	Get().SendPending()
	waitUntilIdle(t)

	relay.expectRequest(t, "event-newer")
	relay.expectNoRequest(t)
}

func TestSendPending_NoDuplicateAfterDelivery(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")

	sendEvent(t, "event-1")
	Get().SendPending()
	waitUntilIdle(t)

	relay.expectRequest(t, "event-1")
	relay.expectNoRequest(t)
}

func TestSendPending_NoDuplicateWhileInFlight(t *testing.T) {
	relay := setupTest(t)
	addDevice(t, "device-1", "token-1")

	relay.responses.Lock()
	Get().Send(Notification{EventID: "event-1"}, devices.Get().GetAll())
	relay.expectRequest(t, "event-1")
	Get().SendPending()
	relay.responses.Unlock()

	relay.expectNoRequest(t)
}
