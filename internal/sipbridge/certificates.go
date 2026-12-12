package sipbridge

import (
	"bytes"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"strings"
	"time"

	"vocat/internal/sipbridge/clientcert"
	"vocat/internal/sipbridge/endpoint"
)

var (
	ErrSIPIssuerUnavailable = errors.New("SIP client CA cannot issue certificates")
	ErrSIPIssueFailed       = errors.New("could not issue SIP client certificate")
)

type CertificateUpdate struct {
	Revision       string `json:"revision"`
	Kind           string `json:"kind"`
	Restore        bool   `json:"restore"`
	CertificatePEM string `json:"certificate_pem"`
	KeyPEM         string `json:"key_pem"`
}

type CertificateInfo struct {
	Subject   string    `json:"subject"`
	Issuer    string    `json:"issuer"`
	ExpiresAt time.Time `json:"expires_at"`
	SHA256    string    `json:"sha256"`
}

type CertificateView struct {
	ServerInvalid   bool              `json:"server_invalid,omitempty"`
	ClientCAInvalid bool              `json:"client_ca_invalid,omitempty"`
	Server          *CertificateInfo  `json:"server,omitempty"`
	ClientRoots     []CertificateInfo `json:"client_roots"`
	CustomServer    bool              `json:"custom_server"`
	CustomClientCA  bool              `json:"custom_client_ca"`
	CanIssue        bool              `json:"can_issue"`
	ClientCAPEM     string            `json:"client_ca_pem"`
}

func publicInfo(cert *x509.Certificate) CertificateInfo {
	sum := sha256.Sum256(cert.Raw)
	return CertificateInfo{
		Subject: cert.Subject.String(), Issuer: cert.Issuer.String(),
		ExpiresAt: cert.NotAfter.UTC(), SHA256: strings.ToUpper(hex.EncodeToString(sum[:])),
	}
}

func (l *listenerSettings) certificateConfig(s savedSettings) endpoint.TLSConfig {
	var cfg endpoint.TLSConfig
	if l.base.TLS != nil {
		cfg = *l.base.TLS
	}
	if s.ServerCertPEM != "" || s.ServerKeyPEM != "" {
		cfg.ServerCertPEM, cfg.ServerKeyPEM = s.ServerCertPEM, s.ServerKeyPEM
	}
	if s.ClientCAPEM != "" {
		cfg.ClientCAPEM = s.ClientCAPEM
	}
	return cfg
}

func (l *listenerSettings) certificateView() *CertificateView {
	s := l.current
	if l.base.TLS == nil && s.ClientCAPEM == "" && s.ServerCertPEM == "" {
		return nil
	}
	cfg := l.certificateConfig(s)
	v := &CertificateView{
		CustomServer: s.ServerCertPEM != "", CustomClientCA: s.ClientCAPEM != "", ClientRoots: []CertificateInfo{},
	}
	// Keep the other half of the form usable during first setup or recovery.
	if cert, err := cfg.ServerCertificate(); err == nil {
		info := publicInfo(cert)
		v.Server = &info
	} else {
		v.ServerInvalid = cfg.CertFile != "" || cfg.KeyFile != "" || v.CustomServer
	}
	roots, err := cfg.ClientRoots()
	if err != nil || len(roots) == 0 {
		v.ClientCAInvalid = cfg.ClientCAFile != "" || v.CustomClientCA
		return v
	}
	var public bytes.Buffer
	for _, root := range roots {
		v.ClientRoots = append(v.ClientRoots, publicInfo(root))
		// Re-encode only validated public DER. Never echo a source file or upload.
		_ = pem.Encode(&public, &pem.Block{Type: "CERTIFICATE", Bytes: root.Raw})
	}
	v.ClientCAPEM = public.String()
	if v.CustomClientCA {
		v.CanIssue = clientcert.CanIssuePEM(public.Bytes(), []byte(s.ClientCAKeyPEM))
	} else if l.clientCAKeyFile != "" {
		v.CanIssue = clientcert.CanIssue(public.Bytes(), l.clientCAKeyFile)
	}
	return v
}

func (b *Bridge) ApplyCertificate(u CertificateUpdate) (SettingsView, error) {
	if b == nil {
		return SettingsView{}, ErrSIPInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkRevision(u.Revision); err != nil {
		return SettingsView{}, err
	}
	l := b.listener
	next := l.current
	if len(u.CertificatePEM) > 256<<10 || len(u.KeyPEM) > 64<<10 ||
		((u.Restore || u.Kind == "generate_ca") && (u.CertificatePEM != "" || u.KeyPEM != "")) {
		return SettingsView{}, ErrSIPInvalid
	}
	switch u.Kind {
	case "server":
		if !u.Restore && (u.CertificatePEM == "" || u.KeyPEM == "") {
			return SettingsView{}, ErrSIPTLSInvalid
		}
		next.ServerCertPEM, next.ServerKeyPEM = u.CertificatePEM, u.KeyPEM
		cfg := l.certificateConfig(next)
		if cfg.ServerCertPEM != "" || cfg.CertFile != "" || cfg.KeyFile != "" {
			if _, err := cfg.ServerCertificate(); err != nil {
				return SettingsView{}, ErrSIPTLSInvalid
			}
		}
	case "client_ca", "generate_ca":
		if u.Kind == "generate_ca" {
			if u.Restore {
				return SettingsView{}, ErrSIPInvalid
			}
			cert, key, err := clientcert.GenerateCA()
			if err != nil {
				return SettingsView{}, ErrSIPIssueFailed
			}
			defer clear(key)
			u.CertificatePEM, u.KeyPEM = string(cert), string(key)
		}
		if !u.Restore && u.CertificatePEM == "" {
			return SettingsView{}, ErrSIPTLSInvalid
		}
		next.ClientCAPEM, next.ClientCAKeyPEM = u.CertificatePEM, u.KeyPEM
		cfg := l.certificateConfig(next)
		if cfg.ClientCAPEM != "" || cfg.ClientCAFile != "" {
			if _, err := cfg.ClientRoots(); err != nil {
				return SettingsView{}, ErrSIPTLSInvalid
			}
		}
		if u.KeyPEM != "" && !clientcert.CanIssuePEM([]byte(u.CertificatePEM), []byte(u.KeyPEM)) {
			return SettingsView{}, ErrSIPTLSInvalid
		}
	default:
		return SettingsView{}, ErrSIPInvalid
	}
	return b.applyLocked(next)
}

// IssueClientCertificate returns a new encrypted handset identity only once.
// It does not modify trust, retain the export password, or rotate the listener.
func (b *Bridge) IssueClientCertificate(revision, password string) ([]byte, string, error) {
	if b == nil {
		return nil, "", ErrSIPInvalid
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.checkRevision(revision); err != nil {
		return nil, "", err
	}
	l := b.listener
	v := l.certificateView()
	if v == nil || !v.CanIssue {
		return nil, "", ErrSIPIssuerUnavailable
	}
	var data []byte
	var err error
	if v.CustomClientCA {
		data, err = clientcert.IssuePEM([]byte(v.ClientCAPEM), []byte(l.current.ClientCAKeyPEM), l.current.Extension, password)
	} else {
		data, err = clientcert.Issue([]byte(v.ClientCAPEM), l.clientCAKeyFile, l.current.Extension, password)
	}
	if errors.Is(err, clientcert.ErrInvalidPassword) {
		return nil, "", ErrSIPInvalid
	}
	if err != nil {
		return nil, "", ErrSIPIssueFailed
	}
	return data, "YakPhone-" + l.current.Extension + "-mTLS.p12", nil
}
