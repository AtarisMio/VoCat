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
}

const tlsHandshakeTimeout = 10 * time.Second

var errNoRegisteredTLSFlow = errors.New("handset has no authenticated SIP TLS connection")

func (cfg TLSConfig) serverConfig() (*tls.Config, error) {
	if cfg.CertFile == "" || cfg.KeyFile == "" || cfg.ClientCAFile == "" {
		return nil, errors.New("SIP TLS requires a server certificate, server key, and client CA file")
	}
	if cfg.ServerName != "" && !validSIPServerName(cfg.ServerName) {
		return nil, errors.New("SIP TLS server name must be a DNS hostname or an IPv4 address")
	}
	loadCertificate := func() (*tls.Certificate, error) {
		pair, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load SIP TLS server keypair: %w", err)
		}
		if cfg.ServerName != "" {
			if pair.Leaf == nil {
				pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
				if err != nil {
					return nil, fmt.Errorf("parse SIP TLS server certificate: %w", err)
				}
			}
			if err := pair.Leaf.VerifyHostname(cfg.ServerName); err != nil {
				return nil, fmt.Errorf("SIP TLS server certificate does not cover the configured hostname: %w", err)
			}
		}
		return &pair, nil
	}
	if _, err := loadCertificate(); err != nil {
		return nil, err
	}
	roots, err := readClientRoots(cfg.ClientCAFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS12, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots,
		SessionTicketsDisabled: true,
		// Read both files for each new handshake so certificate renewals take
		// effect without interrupting currently registered handsets.
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return loadCertificate() },
	}, nil
}

func readClientRoots(path string) (*x509.CertPool, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read SIP TLS client CA file: %w", err)
	}
	roots := x509.NewCertPool()
	count := 0
	for len(bytes.TrimSpace(contents)) > 0 {
		block, rest := pem.Decode(contents)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("SIP TLS client CA file must contain PEM CA certificates")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA || cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0 {
			return nil, errors.New("SIP TLS client CA file contains an invalid CA certificate")
		}
		roots.AddCert(cert)
		contents = rest
		count++
	}
	if count == 0 {
		return nil, errors.New("SIP TLS client CA file contains no certificates")
	}
	return roots, nil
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

func validSIPServerName(name string) bool {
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
