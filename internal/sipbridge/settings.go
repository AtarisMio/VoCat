package sipbridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"time"

	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/store"
)

var (
	ErrSIPInvalid          = errors.New("invalid SIP settings")
	ErrSIPPasswordRequired = errors.New("a new SIP password is required for a different extension")
	ErrSIPBusy             = errors.New("SIP is in use")
	ErrSIPPortUnavailable  = errors.New("SIP listener could not bind")
	ErrSIPTLSInvalid       = errors.New("SIP certificate validation failed")
	ErrSIPRevisionConflict = errors.New("SIP settings changed since they were loaded")
)

// SettingsView intentionally has no password, Digest verifier or private key paths.
type SettingsView struct {
	PublicMTLS           bool             `json:"public_mtls,omitempty"`
	AccountEnabled       bool             `json:"account_enabled"`
	OutboundEnabled      bool             `json:"outbound_enabled"`
	AdditionalExtensions []ExtensionView  `json:"additional_extensions"`
	SetupAvailable       bool             `json:"setup_available,omitempty"`
	Certificates         *CertificateView `json:"certificates,omitempty"`
	Configured           bool             `json:"configured"`
	Enabled              bool             `json:"enabled"`
	Running              bool             `json:"running"`
	Registered           bool             `json:"registered"`
	DeviceID             string           `json:"device_id"`
	ListenIP             string           `json:"listen_ip"`
	LAN                  string           `json:"lan"`
	Port                 int              `json:"port"`
	Extension            string           `json:"extension"`
	Transport            string           `json:"transport"`
	SRTP                 bool             `json:"srtp"`
	MTLS                 bool             `json:"mtls"`
	ServerName           string           `json:"server_name"`
	TLSAvailable         bool             `json:"tls_available"`
	MTLSAvailable        bool             `json:"mtls_available"`
	PasswordSet          bool             `json:"password_set"`
	Revision             string           `json:"revision"`
}

type SettingsUpdate struct {
	AdditionalExtensions []ExtensionUpdate `json:"-"`
	Revision             string
	Enabled              bool
	Port                 int
	Extension            string
	Password             string `json:"-"`
	Transport            string
	SRTP                 bool
	MTLS                 bool
}

// This sensitive row is never returned by a settings endpoint. File-based
// deployments leave the binding and any unmodified PEM fields empty.
type savedSettings struct {
	PrimaryDisabled      bool             `json:"primary_disabled,omitempty"`
	OutboundEnabled      bool             `json:"outbound_enabled,omitempty"`
	AdditionalExtensions []savedExtension `json:"additional_extensions,omitempty"`
	Binding              *webBinding      `json:"binding,omitempty"`
	ServerCertPEM        string           `json:"server_cert_pem,omitempty"`
	ServerKeyPEM         string           `json:"server_key_pem,omitempty"`
	ClientCAPEM          string           `json:"client_ca_pem,omitempty"`
	ClientCAKeyPEM       string           `json:"client_ca_key_pem,omitempty"`
	Enabled              bool             `json:"enabled"`
	Port                 int              `json:"port"`
	Extension            string           `json:"extension"`
	Verifier             string           `json:"digest_ha1"`
	Transport            string           `json:"transport"`
	SRTP                 bool             `json:"srtp"`
	MTLS                 bool             `json:"mtls"`
}

// All listener state is protected by Bridge.mu, including the admission of
// real calls, test calls, and browser media claims.
type listenerSettings struct {
	publicInterface string
	clientCAKeyFile string
	store           *store.Store
	key             string
	base            endpoint.Config
	current         savedSettings
	revision        string
	service         *endpoint.Endpoint
}

func newRevision() string {
	var id [16]byte
	rand.Read(id[:])
	return hex.EncodeToString(id[:])
}

func (b *Bridge) startListener(options Options) error {
	if options.WebSetup {
		return b.startWebListener(options.SettingsStore)
	}
	base := options.Endpoint
	ha1, err := base.Verifier()
	if err != nil {
		return err
	}
	base.Password, base.DigestHA1 = "", ""
	settings := savedSettings{
		Enabled: true, Extension: base.Extension, Port: int(base.Listen.Port()),
		Transport: "udp", Verifier: ha1,
	}
	if base.TLS != nil {
		settings.Transport = "tls"
		settings.MTLS = !base.TLS.DisableClientAuth
		settings.SRTP = true
	}
	l := &listenerSettings{
		clientCAKeyFile: options.ClientCAKeyFile,
		publicInterface: options.PublicInterface,
		base:            base, store: options.SettingsStore, key: "sip.extension." + b.deviceID, revision: newRevision(),
	}
	if l.store != nil {
		saved, err := l.store.AppSetting(b.ctx, l.key)
		switch {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return errors.New("could not load SIP settings")
		default:
			settings = savedSettings{}
			if !saved.Sensitive || json.Unmarshal(saved.Value, &settings) != nil {
				return ErrSIPInvalid
			}
		}
	}
	return b.startSaved(l, settings)
}

func (b *Bridge) startSaved(l *listenerSettings, settings savedSettings) error {
	if err := settings.validateAccounts(b.deviceID); err != nil {
		return err
	}
	// Resolve hardware only after loading the persisted account switches.
	// A removed, disabled primary must not stop unrelated accounts.
	if settings.Enabled && !l.devicesAvailable(b.ctx, settings, b.deviceID) {
		settings.Enabled = false
		b.logger.Warn("SIP listener disabled because an enabled account has no device")
	}
	l.base.OnInvite = b.onInvite
	cfg, err := l.config(settings)
	if err != nil {
		return err
	}
	l.current = settings
	b.listener = l
	if settings.Enabled {
		l.service, err = endpoint.Start(b.ctx, cfg, b.logger)
		if err != nil {
			if l.store == nil {
				return err
			}
			// Keep the settings page accessible for correcting a port conflict
			// or a certificate problem after a restart.
			b.logger.Warn("SIP listener is offline, check the port and certificates")
		}
	}
	return nil
}

func (l *listenerSettings) config(s savedSettings) (endpoint.Config, error) {
	cfg := l.base
	cfg.PublicMTLS = l.publicInterface != ""
	if cfg.PublicMTLS && (s.Transport != "tls" || !s.MTLS || !s.SRTP || !publicInterfaceName.MatchString(l.publicInterface)) {
		return endpoint.Config{}, ErrSIPInvalid
	}
	if s.Port < 1 || s.Port > 65535 || !validExtension(s.Extension) {
		return endpoint.Config{}, ErrSIPInvalid
	}
	cfg.Listen = netip.AddrPortFrom(cfg.Listen.Addr(), uint16(s.Port))
	cfg.Extension, cfg.DigestHA1 = s.Extension, s.Verifier
	cfg.DisablePrimary = s.PrimaryDisabled
	cfg.Additional = make(map[string]string)
	for _, a := range s.AdditionalExtensions {
		if a.Enabled {
			cfg.Additional[a.Extension] = a.Verifier
		}
	}
	if _, err := cfg.Verifier(); err != nil {
		return endpoint.Config{}, ErrSIPInvalid
	}
	switch s.Transport {
	case "udp":
		if s.MTLS || s.SRTP {
			return endpoint.Config{}, ErrSIPInvalid
		}
		cfg.TLS = nil
	case "tls":
		tls := l.certificateConfig(s)
		tls.DisableClientAuth = !s.MTLS
		cfg.TLS = &tls
	default:
		return endpoint.Config{}, ErrSIPInvalid
	}
	return cfg, nil
}

func (l *listenerSettings) running() bool {
	return l.service != nil && !channelClosed(l.service.Done())
}

func (b *Bridge) View() SettingsView {
	if b == nil {
		return SettingsView{}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.viewLocked()
}

func (b *Bridge) viewLocked() SettingsView {
	l := b.listener
	if l == nil {
		return SettingsView{}
	}
	if b.deviceID == "" {
		return SettingsView{SetupAvailable: true, AdditionalExtensions: []ExtensionView{}}
	}
	s := l.current
	view := SettingsView{
		PublicMTLS:     l.publicInterface != "",
		AccountEnabled: !s.PrimaryDisabled, OutboundEnabled: s.OutboundEnabled,
		AdditionalExtensions: make([]ExtensionView, 0, len(s.AdditionalExtensions)),
		SetupAvailable:       s.Binding != nil,
		Configured:           true, Enabled: s.Enabled, Running: l.running(),
		DeviceID: b.deviceID, ListenIP: l.base.Listen.Addr().String(), LAN: l.base.Allowed.String(),
		Port: s.Port, Extension: s.Extension, Transport: s.Transport, SRTP: s.SRTP, MTLS: s.MTLS,
		PasswordSet: s.Verifier != "", Revision: l.revision,
	}
	view.ServerName = l.certificateConfig(s).ServerName
	view.Certificates = l.certificateView()
	view.TLSAvailable = view.Certificates != nil && view.Certificates.Server != nil
	view.MTLSAvailable = view.TLSAvailable && len(view.Certificates.ClientRoots) > 0
	if view.Running {
		_, view.Registered = l.service.Lookup()
	}
	for _, a := range s.AdditionalExtensions {
		row := ExtensionView{Extension: a.Extension, DeviceID: a.DeviceID, Enabled: a.Enabled, OutboundEnabled: a.OutboundEnabled, PasswordSet: a.Verifier != ""}
		if view.Running && a.Enabled {
			_, row.Registered = l.service.LookupExtension(a.Extension)
		}
		view.AdditionalExtensions = append(view.AdditionalExtensions, row)
	}
	return view
}

func (l *listenerSettings) prepare(update SettingsUpdate) (savedSettings, error) {
	s := l.current
	s.Enabled, s.Port, s.Extension = update.Enabled, update.Port, strings.TrimSpace(update.Extension)
	s.Transport, s.SRTP, s.MTLS = update.Transport, update.SRTP, update.MTLS
	if update.Password == "" {
		if s.Extension != l.current.Extension {
			return savedSettings{}, ErrSIPPasswordRequired
		}
	} else {
		if !validPassword(update.Password) {
			return savedSettings{}, ErrSIPInvalid
		}
		cred := endpoint.Config{Extension: s.Extension, Password: update.Password}
		verifier, err := cred.Verifier()
		if err != nil {
			return savedSettings{}, ErrSIPInvalid
		}
		s.Verifier = verifier
	}
	if update.AdditionalExtensions != nil {
		rows, err := l.prepareAccounts(context.Background(), update.AdditionalExtensions)
		if err != nil {
			return savedSettings{}, err
		}
		s.AdditionalExtensions = rows
	}
	return s, nil
}

func (l *listenerSettings) save(ctx context.Context, next savedSettings) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return l.store.UpsertAppSetting(writeCtx, store.AppSetting{Key: l.key, Value: raw, Sensitive: true})
}

// Apply starts a candidate on a free port before retiring the old endpoint.
// For a same-socket change we validate first and rebind the previous endpoint
// on failure. An active call owns its endpoint until all media has stopped.
func (b *Bridge) Apply(update SettingsUpdate) (SettingsView, error) {
	if b == nil {
		return SettingsView{}, ErrSIPInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkRevision(update.Revision); err != nil {
		return SettingsView{}, err
	}
	next, err := b.listener.prepare(update)
	if err != nil {
		return SettingsView{}, err
	}
	return b.applyLocked(next)
}

func (b *Bridge) checkRevision(revision string) error {
	l := b.listener
	if l == nil || l.store == nil || b.deviceID == "" || b.ctx.Err() != nil {
		return ErrSIPInvalid
	}
	if revision == "" || revision != l.revision {
		return ErrSIPRevisionConflict
	}
	return nil
}

func (b *Bridge) applyLocked(next savedSettings) (SettingsView, error) {
	l := b.listener
	if err := next.validateAccounts(b.deviceID); err != nil {
		return SettingsView{}, err
	}
	if reflect.DeepEqual(next, l.current) && l.running() == next.Enabled {
		return b.viewLocked(), nil
	}
	if b.busy || b.test != nil || len(b.claims) > 0 {
		return SettingsView{}, ErrSIPBusy
	}
	if next.Enabled && !l.devicesAvailable(b.ctx, next, b.deviceID) {
		return SettingsView{}, ErrSIPInvalid
	}
	cfg, err := l.config(next)
	if err != nil {
		return SettingsView{}, err
	}
	if next.Enabled && cfg.TLS != nil && cfg.TLS.Validate() != nil {
		return SettingsView{}, ErrSIPTLSInvalid
	}
	// Keep unrelated registrations and active TLS connections when editing
	// accounts, SRTP policy or certificates unused by the current transport.
	if l.running() && next.Enabled {
		oldCfg, _ := l.config(l.current)
		if sameTransport(oldCfg, cfg) {
			if err := l.save(b.ctx, next); err != nil {
				return SettingsView{}, err
			}
			if err := l.service.ReplaceAccounts(cfg); err != nil {
				return SettingsView{}, errors.Join(err, l.save(context.WithoutCancel(b.ctx), l.current))
			}
			l.current, l.revision = next, newRevision()
			return b.viewLocked(), nil
		}
	}
	old := l.service
	sameSocket := l.running() && next.Enabled && next.Port == l.current.Port && next.Transport == l.current.Transport
	if sameSocket {
		old.Close()
	}
	var candidate *endpoint.Endpoint
	if next.Enabled {
		candidate, err = endpoint.Start(b.ctx, cfg, b.logger)
		if err != nil {
			err = ErrSIPPortUnavailable
		}
	}
	if err == nil {
		err = l.save(b.ctx, next)
	}
	if err != nil {
		if candidate != nil {
			candidate.Close()
		}
		if sameSocket {
			previous, _ := l.config(l.current)
			var restoreErr error
			l.service, restoreErr = endpoint.Start(b.ctx, previous, b.logger)
			if restoreErr != nil {
				b.logger.Error("SIP listener could not be restored")
				return SettingsView{}, errors.New("SIP listener recovery failed")
			}
		}
		return SettingsView{}, err
	}
	if old != nil && !sameSocket {
		old.Close()
	}
	l.service, l.current, l.revision = candidate, next, newRevision()
	return b.viewLocked(), nil
}

func sameTransport(a, b endpoint.Config) bool {
	if a.TLS != nil && b.TLS != nil {
		x, y := *a.TLS, *b.TLS
		if x.DisableClientAuth && y.DisableClientAuth {
			x.ClientCAPEM, y.ClientCAPEM = "", ""
			x.ClientCAFile, y.ClientCAFile = "", ""
		}
		if x != y {
			return false
		}
		a.TLS, b.TLS = nil, nil
	}
	return a.Listen == b.Listen && a.Allowed == b.Allowed && a.TLS == b.TLS && a.PublicMTLS == b.PublicMTLS
}
