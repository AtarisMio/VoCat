package sipbridge

import (
	"context"
	"slices"
	"strings"
	"time"

	"vocat/internal/sipbridge/endpoint"
)

// All accounts on this listener use the same TLS identity and media policy.
// An account is resolved by its own extension and by its one configured modem.
type ExtensionView struct {
	DeviceID        string `json:"device_id"`
	Extension       string `json:"extension"`
	Enabled         bool   `json:"enabled"`
	OutboundEnabled bool   `json:"outbound_enabled"`
	PasswordSet     bool   `json:"password_set"`
	Registered      bool   `json:"registered"`
}
type ExtensionUpdate struct {
	DeviceID        string
	Extension       string
	Password        string `json:"-"`
	Enabled         bool
	OutboundEnabled bool
}
type savedExtension struct {
	DeviceID        string `json:"device_id"`
	Extension       string `json:"extension"`
	Verifier        string `json:"digest_ha1"`
	Enabled         bool   `json:"enabled"`
	OutboundEnabled bool   `json:"outbound_enabled"`
}

func accountVerifier(extension, password, previous string) (string, error) {
	if !validExtension(extension) {
		return "", ErrSIPInvalid
	}
	if password == "" {
		if previous == "" {
			return "", ErrSIPPasswordRequired
		}
		return previous, nil
	}
	if !validPassword(password) {
		return "", ErrSIPInvalid
	}
	return (endpoint.Config{Extension: extension, Password: password}).Verifier()
}

func (s savedSettings) routes(primary string) []savedExtension {
	routes := make([]savedExtension, 1, len(s.AdditionalExtensions)+1)
	routes[0] = savedExtension{DeviceID: primary, Extension: s.Extension, Verifier: s.Verifier, Enabled: !s.PrimaryDisabled, OutboundEnabled: s.OutboundEnabled}
	return append(routes, s.AdditionalExtensions...)
}

func (s savedSettings) validateAccounts(primary string) error {
	byDevice, byNumber := map[string]bool{}, map[string]bool{}
	for _, a := range s.routes(primary) {
		if a.DeviceID == "" || !validExtension(a.Extension) || byDevice[a.DeviceID] || byNumber[a.Extension] {
			return ErrSIPInvalid
		}
		if _, err := (endpoint.Config{Extension: a.Extension, DigestHA1: a.Verifier}).Verifier(); err != nil {
			return ErrSIPInvalid
		}
		byDevice[a.DeviceID], byNumber[a.Extension] = true, true
	}
	return nil
}

func (l *listenerSettings) devicesAvailable(ctx context.Context, s savedSettings, primary string) bool {
	if l.store == nil {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, account := range s.routes(primary) {
		if !account.Enabled {
			continue
		}
		if _, err := l.store.Device(ctx, account.DeviceID); err != nil {
			return false
		}
	}
	return true
}

func (l *listenerSettings) prepareAccounts(ctx context.Context, updates []ExtensionUpdate) ([]savedExtension, error) {
	out := make([]savedExtension, 0, len(updates))
	for _, u := range updates {
		device, extension := strings.TrimSpace(u.DeviceID), strings.TrimSpace(u.Extension)
		if _, err := l.store.Device(ctx, device); err != nil {
			return nil, ErrSIPInvalid
		}
		var existing string
		for _, a := range l.current.AdditionalExtensions {
			if device == a.DeviceID && extension == a.Extension {
				existing = a.Verifier
				break
			}
		}
		verifier, err := accountVerifier(extension, u.Password, existing)
		if err != nil {
			return nil, err
		}
		out = append(out, savedExtension{DeviceID: device, Extension: extension, Verifier: verifier, Enabled: u.Enabled, OutboundEnabled: u.OutboundEnabled})
	}
	return out, nil
}

// ApplyDevice updates only the selected device, atomically with its verifier.
// A blank password is safe only when the same device keeps the same identity.
func (b *Bridge) ApplyDevice(revision string, u ExtensionUpdate) (SettingsView, error) {
	if b == nil {
		return SettingsView{}, ErrSIPInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkRevision(revision); err != nil {
		return SettingsView{}, err
	}
	l := b.listener
	s := l.current
	u.DeviceID = strings.TrimSpace(u.DeviceID)
	u.Extension = strings.TrimSpace(u.Extension)
	if u.DeviceID == "" {
		return SettingsView{}, ErrSIPInvalid
	}
	if u.DeviceID == b.deviceID {
		if u.Enabled {
			if _, err := l.store.Device(b.ctx, u.DeviceID); err != nil {
				return SettingsView{}, ErrSIPInvalid
			}
		}
		if u.Extension != s.Extension {
			s.Verifier = ""
		}
		verifier, err := accountVerifier(u.Extension, u.Password, s.Verifier)
		if err != nil {
			return SettingsView{}, err
		}
		s.Extension, s.Verifier, s.PrimaryDisabled, s.OutboundEnabled = u.Extension, verifier, !u.Enabled, u.OutboundEnabled
	} else {
		i := slices.IndexFunc(s.AdditionalExtensions, func(row savedExtension) bool { return row.DeviceID == u.DeviceID })
		s.AdditionalExtensions = slices.Clone(s.AdditionalExtensions)
		if u.Extension == "" && !u.Enabled && u.Password == "" && i >= 0 {
			s.AdditionalExtensions = slices.Delete(s.AdditionalExtensions, i, i+1)
		} else {
			entries, err := l.prepareAccounts(b.ctx, []ExtensionUpdate{u})
			if err != nil {
				return SettingsView{}, err
			}
			if i >= 0 {
				s.AdditionalExtensions[i] = entries[0]
			} else {
				s.AdditionalExtensions = append(s.AdditionalExtensions, entries[0])
			}
		}
	}
	return b.applyLocked(s)
}

// PrepareDeviceChange is called under the server's device configuration
// lock, which serializes hardware changes with account edits. A stopped
// listener can still have enabled accounts. Invalidate pending account forms
// so a stale save cannot silently apply credentials to a replacement modem.
func (b *Bridge) PrepareDeviceChange(deviceID string) bool {
	if b == nil {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listener == nil || b.deviceID == "" {
		return true
	}
	for _, account := range b.listener.current.routes(b.deviceID) {
		if account.DeviceID == deviceID && account.Enabled {
			return false
		}
	}
	b.listener.revision = newRevision()
	return true
}

func (b *Bridge) extensionLocked(deviceID string) string {
	if deviceID == "" || b.listener == nil || !b.listener.current.Enabled {
		return ""
	}
	for _, a := range b.listener.current.routes(b.deviceID) {
		if a.DeviceID == deviceID && a.Enabled {
			return a.Extension
		}
	}
	return ""
}
func (b *Bridge) ExtensionForDevice(deviceID string) string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.extensionLocked(deviceID)
}

func (b *Bridge) HasDevice(deviceID string) bool { return b.ExtensionForDevice(deviceID) != "" }

func (b *Bridge) routeLocked(extension string) (savedExtension, bool) {
	if b.listener != nil && b.listener.current.Enabled {
		for _, a := range b.listener.current.routes(b.deviceID) {
			if a.Extension == extension && a.Enabled {
				return a, true
			}
		}
	}
	return savedExtension{}, false
}

// Do not leak the hardware ID or the receiving phone number into a notification.
func (b *Bridge) NotifyDeviceSMS(ctx context.Context, deviceID, label, sender, message string) (bool, error) {
	extension := b.ExtensionForDevice(deviceID)
	if extension == "" {
		return false, nil
	}
	label = strings.Join(strings.Fields(label), " ")
	if len([]rune(label)) > 48 {
		label = string([]rune(label)[:48])
	}
	if label != "" {
		label += " · "
	}
	return b.sendSMS(ctx, sender, "["+label+extension+"] "+message)
}
