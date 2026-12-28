package notifications

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fxamacker/cbor/v2"
	rootproto "github.com/rootprivacy/root-e2ee-protocol/go-server"

	"root-firmware/pkg/config"
	"root-firmware/pkg/devices"
)

const (
	MaxNotificationDevices = 5
	sendEndpoint           = "/notifications/send"
	uploadPreviewEndpoint  = "/notifications/upload-preview"
	httpTimeout            = 10 * time.Second
)

// NotificationDevice is a device registered to receive notifications
type NotificationDevice struct {
	DeviceID string `cbor:"deviceId"`
	FCMToken string `cbor:"fcmToken"`
}

type Notification struct {
	Title           string
	EventID         string // Only for event detections (cooldown applies)
	Preview         []byte
	AtHomeDetection bool // Suppress notification while user is at home
	OpenProduct     bool // Tap notification to open product view
}

type pendingNotification struct {
	Notification
	body    string
	sending bool
}

type Notifications struct {
	mu          sync.Mutex
	lastEventAt time.Time
	queue       map[string]*pendingNotification // Most recent undelivered notification per device
}

var instance *Notifications
var once sync.Once
var httpClient *http.Client

func Init() {
	once.Do(func() {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DisableKeepAlives = true // An old connection may be dead
		httpClient = &http.Client{Timeout: httpTimeout, Transport: transport}
		instance = &Notifications{queue: make(map[string]*pendingNotification)}
	})
}

// ResetForTesting resets the singleton for test isolation
func ResetForTesting() {
	instance = nil
	once = sync.Once{}
}

func Get() *Notifications {
	if instance == nil {
		panic("notifications not initialized - call Init() first")
	}
	return instance
}

// Enable registers a device for push notifications
// If an entry already exists for this device, it is overwritten
func (n *Notifications) Enable(deviceID, fcmToken string) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	// Verify device is paired
	if _, ok := devices.Get().GetByID(deviceID); !ok {
		return fmt.Errorf("device not paired: %s", deviceID)
	}

	// Remove existing entry for this device (will be replaced)
	filtered := n.entriesWithout(deviceID)

	// Enforce max devices limit
	if len(filtered) >= MaxNotificationDevices {
		return fmt.Errorf("maximum of %d notification devices reached", MaxNotificationDevices)
	}

	filtered = append(filtered, NotificationDevice{DeviceID: deviceID, FCMToken: fcmToken})

	return config.Get().SetKey("notificationDevices", filtered)
}

// Disable removes a device from push notifications
func (n *Notifications) Disable(deviceID string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.queue, deviceID)
	return config.Get().SetKey("notificationDevices", n.entriesWithout(deviceID))
}

// IsEnabled returns whether a specific device has notifications enabled
func (n *Notifications) IsEnabled(deviceID string) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.getToken(deviceID) != ""
}

// GetCooldownMinutes returns the configured notification cooldown in minutes (0 = off)
func (n *Notifications) GetCooldownMinutes() int {
	val, _ := config.Get().GetKey("notificationCooldownMinutes")
	v, _ := val.(uint64)
	return int(v)
}

// SetCooldownMinutes sets the notification cooldown in minutes (0 = off, max 30)
func (n *Notifications) SetCooldownMinutes(minutes int) error {
	if minutes < 0 || minutes > 30 {
		return fmt.Errorf("cooldown must be between 0 and 30 minutes")
	}
	return config.Get().SetKey("notificationCooldownMinutes", minutes)
}

// Send broadcasts a notification to all (passed) devices that have notifications enabled
func (n *Notifications) Send(notification Notification, devices []devices.Device) {
	n.mu.Lock()
	// If it's an event, apply the event detection cooldown
	if notification.EventID != "" {
		if time.Since(n.lastEventAt) < time.Duration(n.GetCooldownMinutes())*time.Minute {
			n.mu.Unlock()
			return
		}
		n.lastEventAt = time.Now()
	}
	// Schedule notification to queue
	for _, device := range devices {
		if n.getToken(device.ID) != "" {
			// Replaces any older undelivered notification
			n.queue[device.ID] = &pendingNotification{Notification: notification, body: device.ProductAlias}
		}
	}
	n.mu.Unlock()

	n.SendPending()
}

// SendPending asynchronously delivers each device's pending notification (new events and ones that failed earlier)
func (n *Notifications) SendPending() {
	relayDomain, productID, err := n.getRelayAndProductID()
	if err != nil {
		log.Printf("Notifications: %v", err)
		return
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	for deviceID, queued := range n.queue {
		if queued.sending { // Already in flight
			continue
		}
		// Look up the token when sending, since it may have changed while the notification was queued
		token := n.getToken(deviceID)
		if token == "" {
			delete(n.queue, deviceID)
			continue
		}
		queued.sending = true

		go func() {
			sent := n.sendNotification(relayDomain, productID, deviceID, token, queued)

			n.mu.Lock()
			defer n.mu.Unlock()
			queued.sending = false // Unsent notifications stay pending for the next retry
			if sent && n.queue[deviceID] == queued {
				delete(n.queue, deviceID)
			}
		}()
	}
}

func (n *Notifications) getRelayAndProductID() (string, string, error) {
	rd, _ := config.Get().GetKey("relayDomain")
	pid, _ := config.Get().GetKey("id")
	relayDomain, _ := rd.(string)
	productID, _ := pid.(string)
	if relayDomain == "" || productID == "" {
		return "", "", fmt.Errorf("relay domain or product ID not configured")
	}
	return relayDomain, productID, nil
}

func (n *Notifications) sendNotification(relayDomain, productID, deviceID, fcmToken string, notification *pendingNotification) bool {
	title := strings.ToUpper(notification.Title)
	data := map[string]string{
		"title":     title,
		"body":      notification.body,
		"productId": productID,
	}
	if notification.EventID != "" {
		data["eventId"] = notification.EventID
	}
	if notification.AtHomeDetection {
		data["atHomeDetection"] = "true"
	}
	if notification.OpenProduct {
		data["openProduct"] = "true"
	}
	if notification.Preview != nil {
		if imageURL := n.uploadEncryptedPreview(relayDomain, deviceID, notification.Preview); imageURL != "" {
			data["imageUrl"] = imageURL
			data["imageEncrypted"] = "true"
		}
	}

	// Data-only message without a top-level "notification" key so Android always
	// routes through the custom messaging service, even when the app is backgrounded
	message := map[string]any{
		"token": fcmToken,
		"data":  data,
		"android": map[string]any{
			"priority": "high",
		},
		"apns": map[string]any{
			"headers": map[string]string{"apns-priority": "10"},
			"payload": map[string]any{
				"aps": map[string]any{
					"alert": map[string]string{
						"title": title,
						"body":  notification.body,
					},
					"sound":           "default",
					"mutable-content": 1,
				},
			},
		},
	}

	jsonBody, err := json.Marshal(map[string]any{"message": message})
	if err != nil {
		log.Printf("Notifications: Failed to marshal payload: %v", err)
		return false
	}

	resp, err := postToRelay(fmt.Sprintf("https://%s%s", relayDomain, sendEndpoint), "application/json", jsonBody)
	if err != nil {
		log.Printf("Notifications: Failed to send: %v", err)
		return false
	}
	resp.Body.Close()
	return true
}

// uploadEncryptedPreview encrypts the preview for a specific device and uploads it to the relay
// Returns the image URL, or empty string on failure
func (n *Notifications) uploadEncryptedPreview(relayDomain, deviceID string, preview []byte) string {
	device, paired := devices.Get().GetByID(deviceID)
	if !paired {
		return ""
	}

	productPrivateKey, err := config.Get().GetProductPrivateKeyP256()
	if err != nil {
		log.Printf("Notifications: Failed to get product private key: %v", err)
		return ""
	}

	session, err := rootproto.DeriveSessionP256(productPrivateKey, device.PublicKey)
	if err != nil {
		log.Printf("Notifications: Failed to derive session: %v", err)
		return ""
	}

	encrypted, err := session.Encrypt(preview, nil)
	if err != nil {
		log.Printf("Notifications: Failed to encrypt preview: %v", err)
		return ""
	}

	resp, err := postToRelay(fmt.Sprintf("https://%s%s", relayDomain, uploadPreviewEndpoint), "application/octet-stream", encrypted)
	if err != nil {
		log.Printf("Notifications: Failed to upload preview: %v", err)
		return ""
	}
	defer resp.Body.Close()

	var result struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		log.Printf("Notifications: Failed to parse upload response: %v", err)
		return ""
	}

	return result.URL
}

func postToRelay(url, contentType string, body []byte) (*http.Response, error) {
	resp, err := httpClient.Post(url, contentType, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("relay returned status %d", resp.StatusCode) // Non-200 responses count as failures
	}
	return resp, nil
}

func (n *Notifications) entriesWithout(deviceID string) []NotificationDevice {
	return slices.DeleteFunc(n.getEntries(), func(e NotificationDevice) bool { return e.DeviceID == deviceID })
}

// getToken returns the push token of a device (empty = device not registered for notifications)
func (n *Notifications) getToken(deviceID string) string {
	for _, entry := range n.getEntries() {
		if entry.DeviceID == deviceID {
			return entry.FCMToken
		}
	}
	return ""
}

func (n *Notifications) getEntries() []NotificationDevice {
	val, ok := config.Get().GetKey("notificationDevices")
	if !ok {
		return []NotificationDevice{}
	}

	var entries []NotificationDevice
	data, err := cbor.Marshal(val)
	if err == nil {
		err = cbor.Unmarshal(data, &entries)
	}
	if err != nil {
		log.Printf("Notifications: Failed to decode notification devices: %v", err)
		return []NotificationDevice{}
	}
	return entries
}
