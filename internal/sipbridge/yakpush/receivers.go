package yakpush

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxReceivers = 16

var (
	ErrReceiver            = errors.New("invalid Yak receiver")
	ErrDuplicate           = errors.New("duplicate Yak receiver")
	ErrReceiverLimit       = errors.New("Yak receiver limit reached")
	ErrReceiverNotFound    = errors.New("Yak receiver not found")
	ErrCallbackUnavailable = errors.New("Yak callback not configured")
	ErrReceiverUnavailable = errors.New("Yak receiver list unavailable")
)

type ReceiverOptions struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	CallsEnabled bool     `json:"calls_enabled"`
	SMSEnabled   bool     `json:"sms_enabled"`
	PreviewBody  bool     `json:"preview_body"`
	Extensions   []string `json:"extensions"`
}

type receiver struct {
	ReceiverOptions
	Config      deviceExport `json:"config"`
	Tag         string       `json:"tag"` // changes when the recipient of pending SMS changes
	CallbackKey string       `json:"callback_key,omitempty"`
	LastReport  string       `json:"last_report_at,omitempty"`
}
type receivers struct {
	Revision      string     `json:"revision"`
	PrimarySource string     `json:"primary_source"`
	Devices       []receiver `json:"devices"`
}
type ReceiverView struct {
	ReceiverOptions
	MaskedConfig    maskedDeviceConfig `json:"masked_config"`
	CallbackEnabled bool               `json:"callback_enabled"`
	LastReport      string             `json:"last_report_at,omitempty"`
}
type ReceiversView struct {
	Devices           []ReceiverView `json:"devices"`
	CallbackAvailable bool           `json:"callback_available"`
	CallbackURL       string         `json:"callback_url,omitempty"`
}

func randomID() string { var b [16]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func newCallbackKey() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
func source(config deviceExport) string {
	body, _ := json.Marshal(config)
	return fmt.Sprintf("%x", sha256.Sum256(body))
}

func maskExport(c deviceExport) maskedDeviceConfig {
	return maskedDeviceConfig{AlertToken: maskDeviceToken(c.AlertToken), Endpoint: c.Endpoint, Environment: c.Environment, PushSecret: secretMask, Token: maskDeviceToken(c.Token), Topic: c.Topic}
}

func (s *Settings) Multi() bool { return s != nil && s.multi }

// EnableReceivers runs once, before starting the supervisor-facing clients.
// Keep the original device.json format for older supervisors and rollback.
func (s *Settings) EnableReceivers(origin string) error {
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Path != "" || origin != "https://"+u.Host {
			return ErrCallbackUnavailable
		}
	}
	s.multi = true
	s.origin = origin
	desired, err := s.readDesired()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	book, err := s.readBook()
	if errors.Is(err, os.ErrNotExist) {
		return s.saveBook(newBook(desired.Config))
	}
	if err != nil {
		return err
	}
	if book.PrimarySource != source(desired.Config) {
		return ErrReceiverUnavailable
	}
	return nil
}

func newBook(config deviceExport) receivers {
	return receivers{PrimarySource: source(config), Devices: []receiver{{
		ReceiverOptions: ReceiverOptions{ID: "primary", Name: "主设备", CallsEnabled: true, SMSEnabled: true, PreviewBody: true, Extensions: []string{}},
		Tag:             randomID(), Config: config,
	}}}
}
func (s *Settings) bookPath() string { return filepath.Join(s.directory, "receivers.json") }

func (s *Settings) readBook() (receivers, error) {
	var b receivers
	path := s.bookPath()
	fi, err := os.Lstat(path)
	if err != nil {
		return b, err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0600 || fi.Size() > 128<<10 {
		return b, ErrReceiverUnavailable
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return b, err
	}
	if json.Unmarshal(raw, &b) != nil || !hexID(b.Revision) || b.check() != nil {
		return receivers{}, ErrReceiverUnavailable
	}
	return b, nil
}

func hexID(id string) bool {
	return len(id) == 32 && strings.Trim(id, "0123456789abcdef") == ""
}
func (b receivers) check() error {
	if len(b.Devices) == 0 || len(b.Devices) > maxReceivers {
		return ErrReceiverLimit
	}
	seen := map[string]bool{}
	for i, d := range b.Devices {
		if (i == 0 && d.ID != "primary") || (i > 0 && !hexID(d.ID)) || !hexID(d.Tag) || !validOptions(d.ReceiverOptions) {
			return ErrReceiver
		}
		if key := d.CallbackKey; key != "" {
			if v, err := base64.RawURLEncoding.Strict().DecodeString(key); err != nil || len(v) != 32 || len(key) != 43 {
				return ErrReceiver
			}
		}
		raw, _ := json.Marshal(d.Config)
		if cfg, err := parseDeviceExport(raw); err != nil || cfg != d.Config || len(cfg.Token) > 512 || len(cfg.AlertToken) > 512 {
			return ErrInvalidDeviceExport
		}
		for _, key := range []string{"id:" + d.ID, "tag:" + d.Tag, strings.ToLower(d.Config.Token), strings.ToLower(d.Config.AlertToken)} {
			if seen[key] {
				return ErrDuplicate
			}
			seen[key] = true
		}
	}
	return nil
}
func validOptions(o ReceiverOptions) bool {
	if o.Name == "" || !utf8.ValidString(o.Name) || utf8.RuneCountInString(o.Name) > 40 || strings.IndexFunc(o.Name, unicode.IsControl) >= 0 || len(o.Extensions) > 64 {
		return false
	}
	for i, ext := range o.Extensions {
		if ext == "" || len(ext) > 16 || strings.Trim(ext, "0123456789") != "" || slices.Contains(o.Extensions[:i], ext) {
			return false
		}
	}
	return true
}
func (s *Settings) saveBook(b receivers) error {
	if err := b.check(); err != nil {
		return err
	}
	b.Revision = randomID()
	raw, err := json.Marshal(b)
	if err != nil || len(raw) > 128<<10 {
		return ErrReceiver
	}
	return writePrivate(s.bookPath(), raw)
}

func writePrivate(path string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".yak-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(raw); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (s *Settings) currentBook() (receivers, error) {
	if !s.Multi() {
		return receivers{}, ErrReceiverUnavailable
	}
	b, err := s.readBook()
	if err != nil {
		return receivers{}, ErrReceiverUnavailable
	}
	d, err := s.readDesired()
	if err != nil || b.PrimarySource != source(d.Config) {
		return receivers{}, ErrReceiverUnavailable
	}
	return b, nil
}

func (b receivers) index(id string) int {
	return slices.IndexFunc(b.Devices, func(d receiver) bool { return d.ID == id })
}

func (s *Settings) Receivers() (ReceiversView, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, err := s.currentBook()
	if err != nil {
		return ReceiversView{}, err
	}
	return s.receiversView(b), nil
}
func (s *Settings) receiversView(b receivers) ReceiversView {
	result := ReceiversView{CallbackAvailable: s.origin != ""}
	for _, d := range b.Devices {
		result.Devices = append(result.Devices, ReceiverView{ReceiverOptions: d.ReceiverOptions, MaskedConfig: maskExport(d.Config), CallbackEnabled: d.CallbackKey != "", LastReport: d.LastReport})
	}
	return result
}

func (s *Settings) UpdateReceiver(options ReceiverOptions, raw string) (ReceiversView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.currentBook()
	if err != nil {
		return ReceiversView{}, err
	}
	raw = strings.TrimSpace(raw)
	options.Name = strings.TrimSpace(options.Name)
	if options.Extensions == nil {
		options.Extensions = []string{}
	}
	if !validOptions(options) || (options.ID == "primary" && raw != "") {
		return ReceiversView{}, ErrReceiver
	}
	if options.ID == "" {
		if raw == "" {
			return ReceiversView{}, ErrInvalidDeviceExport
		}
		if len(b.Devices) >= maxReceivers {
			return ReceiversView{}, ErrReceiverLimit
		}
		options.ID = randomID()
		b.Devices = append(b.Devices, receiver{ReceiverOptions: options, Tag: randomID()})
	}
	i := b.index(options.ID)
	if i < 0 {
		return ReceiversView{}, ErrReceiverNotFound
	}
	d := &b.Devices[i]
	if raw != "" {
		cfg, err := parseDeviceExport([]byte(raw))
		if err != nil {
			return ReceiversView{}, err
		}
		d.replace(cfg)
	}
	if d.SMSEnabled != options.SMSEnabled || !slices.Equal(d.Extensions, options.Extensions) {
		d.Tag = randomID()
	}
	d.ReceiverOptions = options
	if err := s.saveBook(b); err != nil {
		return ReceiversView{}, err
	}
	return s.receiversView(b), nil
}

func (d *receiver) replace(c deviceExport) {
	if c != d.Config {
		d.Config = c
		d.Tag = randomID()
		d.CallbackKey = ""
		d.LastReport = ""
	}
}

func (s *Settings) ReceiverAction(id, action string) (ReceiversView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.currentBook()
	if err != nil {
		return ReceiversView{}, err
	}
	i := b.index(id)
	if i < 0 {
		return ReceiversView{}, ErrReceiverNotFound
	}
	d := &b.Devices[i]
	var link string
	changed := true
	switch action {
	case "copy", "rotate":
		if s.origin == "" {
			return ReceiversView{}, ErrCallbackUnavailable
		}
		if action == "rotate" || d.CallbackKey == "" {
			d.CallbackKey = newCallbackKey()
			d.LastReport = ""
		} else {
			changed = false
		}
		link = s.origin + "/yak/token/" + id + "/" + d.CallbackKey
	case "revoke":
		d.CallbackKey = ""
		d.LastReport = ""
	case "remove":
		if id == "primary" {
			return ReceiversView{}, ErrReceiver
		}
		b.Devices = slices.Delete(b.Devices, i, i+1)
	default:
		return ReceiversView{}, ErrReceiver
	}
	if changed {
		if err := s.saveBook(b); err != nil {
			return ReceiversView{}, err
		}
	}
	result := s.receiversView(b)
	result.CallbackURL = link
	return result, nil
}

func (d receiver) subscribed(ext string) bool {
	return len(d.Extensions) == 0 || slices.Contains(d.Extensions, ext)
}

// CanWake avoids reserving the bridge for a sleeping handset when no
// receiver subscribes to this account. NotifyCall rechecks before sending.
func (s *Settings) CanWake(ext string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if v := s.viewLocked(); !v.CallsEnabled || v.State != "ready" {
		return false
	}
	if !s.Multi() {
		return true
	}
	b, err := s.currentBook()
	return err == nil && slices.ContainsFunc(b.Devices, func(d receiver) bool { return d.CallsEnabled && d.subscribed(ext) })
}

// Each call uses one ID across wake-ups but a separate destination and key.
// In particular a rejection by one handset must not suppress another.
func (s *Settings) NotifyCall(ctx context.Context, c *Client, ext, caller, id string) error {
	return s.WithCalls(func() error {
		if !s.Multi() {
			return c.NotifyCall(ctx, caller, id)
		}
		b, err := s.currentBook()
		if err != nil {
			return err
		}
		var group sync.WaitGroup
		failures := make(chan error, len(b.Devices))
		for _, d := range b.Devices {
			if !d.CallsEnabled || !d.subscribed(ext) {
				continue
			}
			group.Go(func() {
				if err := c.forReceiver(d.ID, b.Revision).NotifyCall(ctx, caller, id); err != nil {
					failures <- err
				}
			})
		}
		group.Wait()
		if len(failures) > 0 {
			return <-failures
		}
		return nil
	})
}

// AlertTarget is safe to keep in the SMS queue. It contains no credentials.
type AlertTarget struct {
	Tag     string `json:"tag"`
	Preview bool   `json:"preview"`
}

func (s *Settings) AlertTargets(ext string) (targets []AlertTarget, multi bool, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, err := s.currentBook()
	if err != nil {
		return nil, false, err
	}
	for _, d := range b.Devices {
		if d.SMSEnabled && d.subscribed(ext) {
			targets = append(targets, AlertTarget{d.Tag, d.PreviewBody})
		}
	}
	return targets, len(b.Devices) > 1, nil
}

// NotifyTarget runs inside WithSMS. Missing, replaced and unsubscribed
// receivers are retired without sending to the replacement.
func (s *Settings) NotifyTarget(ctx context.Context, c *Client, t AlertTarget, ext, title, body string) error {
	b, err := s.currentBook()
	if err != nil {
		return err
	}
	for _, d := range b.Devices {
		if d.Tag != t.Tag || !d.SMSEnabled || !d.subscribed(ext) {
			continue
		}
		client := c.forReceiver(d.ID, b.Revision)
		if t.Preview && d.PreviewBody && body != "" {
			return client.NotifyPreview(ctx, title, body)
		}
		return client.NotifyAlert(ctx)
	}
	return nil
}

func (s *Settings) updateReport(id, key, token string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.currentBook()
	if err != nil {
		return false
	}
	i := b.index(id)
	if i < 0 || !validKey(b.Devices[i].CallbackKey, key) {
		return false
	}
	d := &b.Devices[i]
	// A report updates only the VoIP destination. Do not replace an SMS
	// subscription, bump the SIP backlog revision or restart the relay.
	now := time.Now().UTC()
	if strings.EqualFold(d.Config.Token, token) {
		if last, err := time.Parse(time.RFC3339, d.LastReport); err == nil && now.Sub(last) < time.Minute {
			return true
		}
	} else {
		d.Config.Token = token
	}
	d.LastReport = now.Format(time.RFC3339)
	return s.saveBook(b) == nil
}
