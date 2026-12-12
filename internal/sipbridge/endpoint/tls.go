package endpoint

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/emiago/sipgo/sip"
)

// TLSConfig secures the SIP listener with a server keypair and dedicated
// trust roots for handset client certificates.
type TLSConfig struct {
	CertFile     string
	KeyFile      string
	ClientCAFile string
	ServerName   string
	// An uploaded keypair and uploaded client roots independently override
	// their file counterparts. Never mix one half of a keypair with a file.
	ServerCertPEM string `json:"-"`
	ServerKeyPEM  string `json:"-"`
	ClientCAPEM   string `json:"-"`
	// Mutual TLS is required unless the administrator explicitly opts out.
	DisableClientAuth bool
}

const tlsHandshakeTimeout = 10 * time.Second

var errNoRegisteredTLSFlow = errors.New("handset has no authenticated SIP TLS connection")

// Validate preflights the listener credentials without binding a listener.
func (cfg TLSConfig) Validate() error {
	_, err := cfg.serverConfig()
	return err
}

// Certificates returns the effective public certificates for inspection.
// Check configured client roots even when client authentication is disabled.
func (cfg TLSConfig) Certificates() (server *x509.Certificate, clientCAs []*x509.Certificate, err error) {
	server, err = cfg.ServerCertificate()
	if err != nil {
		return nil, nil, err
	}
	clientCAs, err = cfg.ClientRoots()
	if err != nil {
		return nil, nil, err
	}
	return server, clientCAs, nil
}

// ServerCertificate validates the server keypair and returns just its public leaf.
func (cfg TLSConfig) ServerCertificate() (*x509.Certificate, error) {
	pair, err := cfg.serverCertificate()
	if err != nil {
		return nil, err
	}
	return pair.Leaf, nil
}

func (cfg TLSConfig) serverConfig() (*tls.Config, error) {
	if cfg.DisableClientAuth {
		// A stale, unused CA should not prevent server-only TLS.
		cfg.ClientCAFile, cfg.ClientCAPEM = "", ""
	}
	_, clientCAs, err := cfg.Certificates()
	if err != nil {
		return nil, err
	}
	config := &tls.Config{
		MinVersion:             tls.VersionTLS12,
		SessionTicketsDisabled: true,
		// Re-read mounted keypairs on new handshakes to pick up renewals.
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cfg.serverCertificate() },
	}
	if !cfg.DisableClientAuth {
		// In TLS 1.2 the handset certificate is visible on the wire. In
		// TLS 1.3 the peer still sees the list in CertificateRequest before
		// authenticating. Keep the private trust pool out of ClientCAs.
		config.MinVersion = tls.VersionTLS13
		roots := x509.NewCertPool()
		for _, ca := range clientCAs {
			roots.AddCert(ca)
		}
		// The TLS stack requires proof of possession. VerifyConnection
		// independently validates the chain against only our handset CAs.
		config.ClientAuth = tls.RequireAnyClientCert
		config.VerifyConnection = func(state tls.ConnectionState) error {
			return verifyHandset(state.PeerCertificates, roots)
		}
	}
	return config, nil
}

func verifyHandset(chain []*x509.Certificate, roots *x509.CertPool) error {
	if len(chain) == 0 || roots == nil {
		return errors.New("missing client certificate or trust roots")
	}
	leaf := chain[0]
	if leaf.IsCA || (leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0) {
		return errors.New("invalid client certificate usage")
	}
	intermediates := x509.NewCertPool()
	for _, cert := range chain[1:] {
		intermediates.AddCert(cert)
	}
	_, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	return err
}

func (cfg TLSConfig) serverCertificate() (*tls.Certificate, error) {
	if cfg.ServerName != "" && !ValidSIPServerName(cfg.ServerName) {
		return nil, errors.New("SIP TLS server name must be a DNS hostname or an IPv4 address")
	}
	certPEM, keyPEM := []byte(cfg.ServerCertPEM), []byte(cfg.ServerKeyPEM)
	if cfg.ServerCertPEM == "" && cfg.ServerKeyPEM == "" {
		if cfg.CertFile == "" || cfg.KeyFile == "" {
			return nil, errors.New("SIP TLS requires a server certificate and server key")
		}
		var err error
		if certPEM, err = os.ReadFile(cfg.CertFile); err != nil {
			return nil, fmt.Errorf("read SIP TLS server certificate: %w", err)
		}
		if keyPEM, err = os.ReadFile(cfg.KeyFile); err != nil {
			return nil, fmt.Errorf("read SIP TLS server key: %w", err)
		}
	}
	chain, err := certificateBundle(certPEM)
	if err != nil {
		return nil, fmt.Errorf("SIP TLS server certificate: %w", err)
	}
	key, rest := nextPEM(keyPEM)
	if key == nil || len(rest) != 0 || (key.Type != "PRIVATE KEY" && key.Type != "EC PRIVATE KEY" && key.Type != "RSA PRIVATE KEY") {
		return nil, errors.New("SIP TLS requires a single unencrypted PEM private key")
	}
	// Do not serve a partial chain if the TLS decoder skips a PEM block.
	pair, err := tls.X509KeyPair(bytes.TrimSpace(certPEM), bytes.TrimSpace(keyPEM))
	if err != nil || len(pair.Certificate) != len(chain) {
		return nil, errors.New("invalid or mismatched SIP TLS server keypair")
	}
	leaf := chain[0]
	if leaf.IsCA || (leaf.KeyUsage != 0 && leaf.KeyUsage&x509.KeyUsageDigitalSignature == 0) {
		return nil, errors.New("SIP TLS requires a non-CA signing certificate")
	}
	if err := verifyBundle(chain, cfg.ServerName, x509.ExtKeyUsageServerAuth); err != nil {
		return nil, fmt.Errorf("invalid SIP TLS server certificate chain: %w", err)
	}
	pair.Leaf = leaf
	return &pair, nil
}

// ClientRoots validates the handset trust anchors independently of the server.
func (cfg TLSConfig) ClientRoots() ([]*x509.Certificate, error) {
	contents := []byte(cfg.ClientCAPEM)
	if cfg.ClientCAPEM == "" {
		if cfg.ClientCAFile == "" {
			if cfg.DisableClientAuth {
				return nil, nil
			}
			return nil, errors.New("SIP mutual TLS requires a client CA")
		}
		var err error
		contents, err = os.ReadFile(cfg.ClientCAFile)
		if err != nil {
			return nil, fmt.Errorf("read SIP TLS client CA file: %w", err)
		}
	}
	roots, err := certificateBundle(contents)
	if err != nil {
		return nil, fmt.Errorf("SIP TLS client CA: %w", err)
	}
	for _, ca := range roots {
		if !ca.IsCA || ca.KeyUsage != 0 && ca.KeyUsage&x509.KeyUsageCertSign == 0 {
			return nil, errors.New("SIP TLS requires certificate-signing client CAs")
		}
		if err := verifyBundle([]*x509.Certificate{ca}, "", x509.ExtKeyUsageClientAuth); err != nil {
			return nil, fmt.Errorf("invalid SIP TLS client CA: %w", err)
		}
	}
	return roots, nil
}

// Check validity, DNS, usage and the chain as sent. The final supplied
// certificate can be an intermediate when the handset already has its issuer.
// This checks the uploaded chain, not the handset's independent trust store.
func verifyBundle(chain []*x509.Certificate, name string, usage x509.ExtKeyUsage) error {
	opts := x509.VerifyOptions{
		Roots: x509.NewCertPool(), Intermediates: x509.NewCertPool(),
		DNSName: name, KeyUsages: []x509.ExtKeyUsage{usage},
	}
	opts.Roots.AddCert(chain[len(chain)-1])
	for i := 1; i < len(chain)-1; i++ {
		opts.Intermediates.AddCert(chain[i])
	}
	verified, err := chain[0].Verify(opts)
	if err != nil {
		return err
	}
	for _, path := range verified {
		if slices.EqualFunc(path, chain, (*x509.Certificate).Equal) {
			return nil
		}
	}
	return errors.New("unexpected or out-of-order certificates in chain")
}

// pem.Decode normally skips arbitrary text and broken blocks before a
// well-formed block. Reject those and any unexpected headers instead.
func nextPEM(data []byte) (*pem.Block, []byte) {
	data = bytes.TrimSpace(data)
	begin := []byte("-----BEGIN ")
	block, rest := pem.Decode(data)
	if block == nil || len(block.Headers) != 0 || !bytes.HasPrefix(data, begin) || bytes.Count(data[:len(data)-len(rest)], begin) != 1 {
		return nil, nil
	}
	return block, bytes.TrimSpace(rest)
}

func certificateBundle(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	for len(data) > 0 {
		block, rest := nextPEM(data)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("expected only PEM certificates")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("invalid X.509 certificate")
		}
		certs = append(certs, cert)
		data = rest
	}
	if len(certs) == 0 {
		return nil, errors.New("missing PEM certificates")
	}
	return certs, nil
}

func registrationTLSFlow(tx sip.ServerTransaction) *tlsFlow {
	serverTx, ok := tx.(*sip.ServerTx)
	if !ok {
		return nil
	}
	return connectionTLSFlow(serverTx.Connection())
}

func connectionTLSFlow(conn sip.Connection) *tlsFlow {
	tcp, ok := conn.(*sip.TCPConnection)
	if !ok {
		return nil
	}
	flow, _ := tcp.Conn.(*tlsFlow)
	return flow
}

func reuseOnlyTLS() sip.TransportLayerOption {
	// SIPgo normally opens an outgoing connection when the peer disappears
	// from its pool. Only a TLS connection initiated and registered by the
	// handset is suitable for this endpoint.
	return sip.WithTransportLayerTransports(sip.TransportsConfig{TLS: &sip.TransportTLS{
		TransportTCP: &sip.TransportTCP{
			WriteTimeout: 5 * time.Second,
			DialerCreate: func(net.Addr) net.Dialer {
				return net.Dialer{Control: func(string, string, syscall.RawConn) error { return errNoRegisteredTLSFlow }}
			},
		},
	}})
}

type tlsFlowListener struct {
	net.Listener
	allowed netip.Prefix
}

func (l tlsFlowListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		peer, err := netip.ParseAddrPort(conn.RemoteAddr().String())
		if err == nil && l.allowed.Contains(peer.Addr()) {
			return &tlsFlow{Conn: conn.(*tls.Conn), done: make(chan struct{})}, nil
		}
		_ = conn.Close()
	}
}

type tlsFlow struct {
	*tls.Conn
	registered atomic.Bool
	done       chan struct{}
	closeOnce  sync.Once
}

func (c *tlsFlow) Close() error {
	c.closeOnce.Do(func() { close(c.done) })
	return c.Conn.Close()
}

func (c *tlsFlow) Read(buf []byte) (int, error) {
	if !c.ConnectionState().HandshakeComplete {
		// SIPgo reads each accepted connection independently. A slow TLS
		// handshake must not block Accept or occupy a socket indefinitely.
		if err := c.SetDeadline(time.Now().Add(tlsHandshakeTimeout)); err != nil {
			return 0, err
		}
		if err := c.Handshake(); err != nil {
			return 0, err
		}
		if err := c.SetDeadline(time.Time{}); err != nil {
			return 0, err
		}
	}
	return c.Conn.Read(buf)
}

func (c *tlsFlow) Write(buf []byte) (int, error) {
	// A racing connection from a reused peer address cannot receive SIPgo's
	// outbound requests until it authenticates REGISTER on that very flow.
	// SIPgo writes each complete message, or a short CRLF keepalive, at once.
	if !c.registered.Load() && len(buf) > 4 && !bytes.HasPrefix(buf, []byte("SIP/2.0 ")) {
		return 0, errNoRegisteredTLSFlow
	}
	return c.Conn.Write(buf)
}

// ValidSIPServerName checks SIP listener DNS names and IPv4 addresses.
func ValidSIPServerName(name string) bool {
	if addr, err := netip.ParseAddr(name); err == nil {
		return addr.Is4() && !addr.IsUnspecified() && !addr.IsMulticast()
	}
	if len(name) > 253 {
		return false
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, char := range label {
			if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-') {
				return false
			}
		}
	}
	return true
}
