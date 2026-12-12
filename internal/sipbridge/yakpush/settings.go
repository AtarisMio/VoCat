package yakpush

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"
)

const maxDeviceExport = 16 << 10

var ErrInvalidDeviceExport = errors.New("YakPhone export must be production JSON with its original tokens and push secret")
var ErrDeviceExportRequired = errors.New("a YakPhone device export is needed before push can be enabled")

type deviceExport struct {
	AlertToken  string `json:"alert_token"`
	Endpoint    string `json:"endpoint"`
	Environment string `json:"environment"`
	PushSecret  string `json:"push_secret"`
	Token       string `json:"token"`
	Topic       string `json:"topic"`
}

type desiredSettings struct {
	Revision     string       `json:"revision"`
	CallsEnabled bool         `json:"calls_enabled"`
	SMSEnabled   bool         `json:"sms_enabled"`
	Config       deviceExport `json:"config"`
}

type maskedDeviceConfig struct {
	AlertToken  string `json:"alert_token"`
	Endpoint    string `json:"endpoint"`
	Environment string `json:"environment"`
	PushSecret  string `json:"push_secret"`
	Token       string `json:"token"`
	Topic       string `json:"topic"`
}

// SettingsView contains only state and masked credentials safe for readback.
type SettingsView struct {
	Available    bool                `json:"available"`
	Configured   bool                `json:"configured"`
	CallsEnabled bool                `json:"calls_enabled"`
	SMSEnabled   bool                `json:"sms_enabled"`
	State        string              `json:"state"`
	MaskedConfig *maskedDeviceConfig `json:"masked_config,omitempty"`
}

const secretMask = "••••••••"

func maskDeviceToken(value string) string {
	if len(value) < 12 || !validDeviceToken(value) {
		return secretMask
	}
	return secretMask + value[len(value)-4:]
}

// Settings coordinates a private desired configuration and acknowledgement
// with the local relay supervisor. The relay acknowledges only applied revisions.
type Settings struct {
	multi      bool
	origin     string
	directory  string
	httpsProxy netip.Addr
	mu         sync.RWMutex
}

func OpenSettings(directory string, httpsProxy netip.Addr) (*Settings, error) {
	if !filepath.IsAbs(directory) {
		return nil, errors.New("YakPhone settings directory must be absolute")
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("YakPhone settings directory must exist and be private")
	}
	return &Settings{directory: directory, httpsProxy: httpsProxy}, nil
}

func (s *Settings) HTTPSProxyIP() netip.Addr { return s.httpsProxy }

func (s *Settings) View() SettingsView {
	if s == nil {
		return SettingsView{State: "unconfigured"}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.viewLocked()
}

func (s *Settings) viewLocked() SettingsView {
	view := SettingsView{Available: true, State: "unconfigured"}
	desired, err := s.readDesired()
	if errors.Is(err, os.ErrNotExist) {
		return view
	}
	if err != nil {
		view.State = "error"
		return view
	}
	view.Configured = true
	view.CallsEnabled, view.SMSEnabled = desired.CallsEnabled, desired.SMSEnabled
	config := desired.Config
	if s.Multi() {
		book, bookErr := s.currentBook()
		if bookErr != nil {
			view.State = "error"
			return view
		}
		config = book.Devices[0].Config
	}
	masked := maskExport(config)
	view.MaskedConfig = &masked
	view.State = "applying"
	var status struct {
		Revision string `json:"revision"`
		State    string `json:"state"`
	}
	raw, err := os.ReadFile(filepath.Join(s.directory, "status.json"))
	if err == nil && json.Unmarshal(raw, &status) == nil && status.Revision == desired.Revision &&
		(status.State == "ready" || status.State == "error") {
		view.State = status.State
	}
	return view
}

// Save changes the enabled features and optionally replaces the stored device.
func (s *Settings) Save(raw string, callsEnabled, smsEnabled bool) (SettingsView, error) {
	raw = strings.TrimSpace(raw)
	var replacement deviceExport
	if raw != "" {
		var err error
		replacement, err = parseDeviceExport([]byte(raw))
		if err != nil {
			return SettingsView{}, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	desired, readErr := s.readDesired()
	if raw == "" && readErr != nil {
		if errors.Is(readErr, os.ErrNotExist) {
			if !callsEnabled && !smsEnabled {
				return SettingsView{Available: true, State: "unconfigured"}, nil
			}
			return SettingsView{}, ErrDeviceExportRequired
		}
		return SettingsView{}, readErr
	}
	var book receivers
	var before []byte
	if s.Multi() {
		switch {
		case readErr == nil:
			var err error
			book, err = s.currentBook()
			if err != nil {
				return SettingsView{}, err
			}
			if raw != "" {
				before, err = json.Marshal(book)
				if err != nil {
					return SettingsView{}, err
				}
				book.Devices[0].replace(replacement)
				book.PrimarySource = source(replacement)
				if err := book.check(); err != nil {
					return SettingsView{}, err
				}
			}
		case errors.Is(readErr, os.ErrNotExist):
			book = newBook(replacement)
		default:
			return SettingsView{}, readErr
		}
	}
	if readErr == nil && desired.CallsEnabled == callsEnabled && desired.SMSEnabled == smsEnabled &&
		(raw == "" || desired.Config == replacement) {
		if s.Multi() && raw != "" {
			if err := s.saveBook(book); err != nil {
				return SettingsView{}, err
			}
		}
		return s.viewLocked(), nil
	}
	if raw != "" {
		desired.Config = replacement
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return SettingsView{}, err
	}
	desired.Revision = hex.EncodeToString(random[:])
	desired.CallsEnabled, desired.SMSEnabled = callsEnabled, smsEnabled
	data, err := json.Marshal(desired)
	if err != nil {
		return SettingsView{}, err
	}
	if s.Multi() && raw != "" {
		if err := s.saveBook(book); err != nil {
			return SettingsView{}, err
		}
	}
	if err := writePrivate(filepath.Join(s.directory, "device.json"), data); err != nil {
		if s.Multi() && raw != "" {
			if before != nil {
				err = errors.Join(err, writePrivate(s.bookPath(), before))
			} else {
				err = errors.Join(err, os.Remove(s.bookPath()))
			}
		}
		return SettingsView{}, err
	}
	return s.viewLocked(), nil
}

func (s *Settings) readDesired() (desiredSettings, error) {
	var desired desiredSettings
	raw, err := os.ReadFile(filepath.Join(s.directory, "device.json"))
	if err != nil {
		return desired, err
	}
	if err := json.Unmarshal(raw, &desired); err != nil || len(desired.Revision) != 32 {
		return desiredSettings{}, ErrInvalidDeviceExport
	}
	return desired, nil
}

func (s *Settings) AllowsCalls() bool {
	view := s.View()
	return view.CallsEnabled && view.State == "ready"
}

func (s *Settings) SMSRevision() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	desired, _ := s.readDesired()
	return desired.Revision
}

// SMSState snapshots the subscription and its supervisor acknowledgment
// together, so a change of phone cannot race queue selection.
func (s *Settings) SMSState() (revision string, enabled, ready bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	desired, err := s.readDesired()
	if err != nil {
		return "", false, false
	}
	return desired.Revision, desired.SMSEnabled, s.viewLocked().State == "ready"
}

type smsRevisionKey struct{}

// ContextWithSMSRevision binds a queued message to the configuration under
// which it was selected, so retries cannot deliver it to a replacement device.
func ContextWithSMSRevision(ctx context.Context, revision string) context.Context {
	return context.WithValue(ctx, smsRevisionKey{}, revision)
}

func (s *Settings) WithCalls(send func() error) error {
	return s.withPush(false, nil, send)
}

func (s *Settings) WithSMS(ctx context.Context, send func() error) error {
	var expected *string
	if revision, ok := ctx.Value(smsRevisionKey{}).(string); ok {
		expected = &revision
	}
	return s.withPush(true, expected, send)
}

func (s *Settings) withPush(sms bool, expected *string, send func() error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if expected != nil {
		desired, err := s.readDesired()
		if err != nil || desired.Revision != *expected {
			return nil
		}
	}
	view := s.viewLocked()
	if view.State != "ready" || (sms && !view.SMSEnabled) || (!sms && !view.CallsEnabled) {
		return nil
	}
	return send()
}

func parseDeviceExport(raw []byte) (deviceExport, error) {
	var value deviceExport
	const endpoint = "https://api.push.apple.com"
	const topic = "com.yakteam.phone.voip"
	if len(raw) > maxDeviceExport || !utf8.Valid(raw) || json.Unmarshal(raw, &value) != nil ||
		value.Environment != "production" || (value.Endpoint != "" && value.Endpoint != endpoint) ||
		(value.Topic != "" && value.Topic != topic) || !validDeviceToken(value.Token) ||
		!validDeviceToken(value.AlertToken) || strings.EqualFold(value.Token, value.AlertToken) {
		return deviceExport{}, ErrInvalidDeviceExport
	}
	secret, err := base64.StdEncoding.Strict().DecodeString(value.PushSecret)
	if err != nil || len(secret) != 32 || base64.StdEncoding.EncodeToString(secret) != value.PushSecret || repeatedBytes(secret) {
		return deviceExport{}, ErrInvalidDeviceExport
	}
	value.Endpoint, value.Topic = endpoint, topic
	return value, nil
}

func validDeviceToken(raw string) bool {
	value, err := hex.DecodeString(raw)
	return err == nil && len(value) > 1 && !repeatedBytes(value)
}

func repeatedBytes(value []byte) bool {
	return bytes.Count(value, value[:1]) == len(value)
}
