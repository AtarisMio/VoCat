package sipbridge

import (
	"encoding/json"
	"errors"
	"net/netip"
	"strings"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/store"
)

// One row atomically holds the listener binding and all overrides for a
// web-created extension. Explicitly provisioned listeners use their own rows.
const webSettingsKey = "sip.web"

type webBinding struct {
	DeviceID   string `json:"device_id"`
	ListenIP   string `json:"listen_ip"`
	LAN        string `json:"lan"`
	ServerName string `json:"server_name"`
}

type SetupRequest struct {
	Revision   string `json:"revision"`
	DeviceID   string `json:"device_id"`
	ListenIP   string `json:"listen_ip"`
	LAN        string `json:"lan"`
	ServerName string `json:"server_name"`
	Port       int    `json:"port"`
	Extension  string `json:"extension"`
	Password   string `json:"password"`
}

func (b *Bridge) startWebListener(db *store.Store) error {
	if db == nil {
		return ErrSIPInvalid
	}
	l := &listenerSettings{store: db, key: webSettingsKey, revision: newRevision()}
	row, err := db.AppSetting(b.ctx, l.key)
	if errors.Is(err, store.ErrNotFound) {
		b.listener = l
		return nil
	}
	if err != nil {
		return errors.New("could not load SIP listener")
	}
	var s savedSettings
	if !row.Sensitive || json.Unmarshal(row.Value, &s) != nil || s.Binding == nil {
		return ErrSIPInvalid
	}
	l.base, err = webConfig(s)
	if err != nil {
		return err
	}
	b.deviceID = s.Binding.DeviceID
	return b.startSaved(l, s)
}

func webConfig(s savedSettings) (endpoint.Config, error) {
	binding := s.Binding
	addr, err := netip.ParseAddr(binding.ListenIP)
	lan, lanErr := netip.ParsePrefix(binding.LAN)
	if err != nil || lanErr != nil || !localIPv4(addr) || !privatePrefix(lan) || !lan.Contains(addr) ||
		s.Port < 1 || s.Port > 65535 || !validExtension(s.Extension) || binding.DeviceID == "" ||
		!endpoint.ValidSIPServerName(binding.ServerName) {
		return endpoint.Config{}, ErrSIPInvalid
	}
	return endpoint.Config{
		Listen: netip.AddrPortFrom(addr, uint16(s.Port)), Allowed: lan.Masked(),
		TLS: &endpoint.TLSConfig{ServerName: binding.ServerName},
	}, nil
}

// Setup creates only a disabled listener. No unencrypted port is opened
// while the administrator configures the server and client certificates.
func (b *Bridge) Setup(r SetupRequest) (SettingsView, error) {
	if b == nil {
		return SettingsView{}, ErrSIPInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.listener
	if l == nil || l.key != webSettingsKey || l.current.Enabled ||
		(b.deviceID == "" && r.Revision != "") || (b.deviceID != "" && r.Revision != l.revision) {
		return SettingsView{}, ErrSIPRevisionConflict
	}
	if b.busy || b.test != nil || len(b.claims) > 0 {
		return SettingsView{}, ErrSIPBusy
	}
	binding := &webBinding{
		DeviceID: strings.TrimSpace(r.DeviceID), ListenIP: strings.TrimSpace(r.ListenIP),
		LAN: strings.TrimSpace(r.LAN), ServerName: strings.TrimSpace(r.ServerName),
	}
	if binding.ServerName == "" {
		binding.ServerName = binding.ListenIP
	}
	s, err := l.prepare(SettingsUpdate{
		Extension: r.Extension, Password: r.Password, Port: r.Port,
		Transport: l.current.Transport, MTLS: l.current.MTLS, SRTP: l.current.SRTP,
	})
	if err != nil {
		return SettingsView{}, err
	}
	if s.Verifier == "" {
		return SettingsView{}, ErrSIPPasswordRequired
	}
	s.Binding = binding
	if b.deviceID == "" {
		s.Transport, s.MTLS, s.SRTP = "tls", true, true
	}
	cfg, err := webConfig(s)
	if err != nil {
		return SettingsView{}, err
	}
	if _, err := l.store.Device(b.ctx, binding.DeviceID); err != nil {
		return SettingsView{}, ErrSIPInvalid
	}
	if err := s.validateAccounts(binding.DeviceID); err != nil {
		return SettingsView{}, err
	}
	if b.deviceID != "" && b.deviceID != binding.DeviceID {
		return SettingsView{}, ErrSIPInvalid
	}
	cfg.OnInvite = b.onInvite
	if err := l.save(b.ctx, s); err != nil {
		return SettingsView{}, err
	}
	b.deviceID = binding.DeviceID
	l.base, l.current, l.revision = cfg, s, newRevision()
	return b.viewLocked(), nil
}

// DeviceID can become available after the initial web setup.
func (b *Bridge) DeviceID() string {
	if b == nil {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.deviceID
}
