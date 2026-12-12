package endpoint

import (
	"bufio"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func TestMutualTLSHandshakePrivacy(t *testing.T) {
	cfg, client := sharedConfig(t)
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	t.Run("TLS 1.2 is refused", func(t *testing.T) {
		phone := client.Clone()
		phone.MinVersion, phone.MaxVersion = tls.VersionTLS12, tls.VersionTLS12
		if err := testTLSPhone(t, e.address, phone).Handshake(); err == nil {
			t.Fatal("accepted TLS 1.2")
		}
	})
	t.Run("no issuer names are disclosed", func(t *testing.T) {
		phone := client.Clone()
		phone.MinVersion = tls.VersionTLS13
		var called bool
		phone.GetClientCertificate = func(cri *tls.CertificateRequestInfo) (*tls.Certificate, error) {
			called = true
			if len(cri.AcceptableCAs) != 0 {
				t.Error("CertificateRequest exposed client CA names")
			}
			return &tls.Certificate{}, nil
		}
		conn := testTLSPhone(t, e.address, phone)
		if err := conn.Handshake(); err != nil {
			t.Fatal(err)
		}
		if !called {
			t.Fatal("mTLS did not request a client certificate")
		}
	})
}

func TestMutualTLSVerifiesHandsetChain(t *testing.T) {
	cfg, client := sharedConfig(t)
	root := newTestCertificate(t, nil, 10, 0)
	cfg.TLS.ClientCAPEM = certPEM(root)
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	// Reissue test leaves with specific restrictions, signed by the configured root.
	issue := func(serial int64, tweak func(*x509.Certificate)) testCertificate {
		t.Helper()
		c := newTestCertificate(t, &root, serial, x509.ExtKeyUsageClientAuth)
		template := *c.cert
		tweak(&template)
		der, err := x509.CreateCertificate(rand.Reader, &template, root.cert, &c.key.PublicKey, root.key)
		if err != nil {
			t.Fatal(err)
		}
		c.cert, err = x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		c.pair.Certificate, c.pair.Leaf = [][]byte{der}, c.cert
		return c
	}
	intermediate := issue(11, func(c *x509.Certificate) { c.IsCA = true; c.KeyUsage |= x509.KeyUsageCertSign })
	leaf := newTestCertificate(t, &intermediate, 12, x509.ExtKeyUsageClientAuth)
	chain := leaf.pair
	chain.Certificate = [][]byte{leaf.cert.Raw, intermediate.cert.Raw}
	foreignRoot := newTestCertificate(t, nil, 13, 0)
	foreign := newTestCertificate(t, &foreignRoot, 14, x509.ExtKeyUsageClientAuth)
	foreign.pair.Certificate = append(foreign.pair.Certificate, foreignRoot.cert.Raw)
	for _, test := range []struct {
		name  string
		cert  tls.Certificate
		valid bool
	}{
		{"intermediate provided", chain, true},
		{"missing intermediate", leaf.pair, false},
		{"untrusted root provided", foreign.pair, false},
		{"wrong EKU", newTestCertificate(t, &root, 15, x509.ExtKeyUsageServerAuth).pair, false},
		{"expired", issue(16, func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) }).pair, false},
		{"not yet valid", issue(17, func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Minute) }).pair, false},
		{"encryption only", issue(18, func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageKeyEncipherment }).pair, false},
		{"CA as handset", intermediate.pair, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			phone := client.Clone()
			phone.MinVersion = tls.VersionTLS13
			phone.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &test.cert, nil }
			conn := testTLSPhone(t, e.address, phone)
			if err := conn.Handshake(); err != nil {
				t.Fatal(err)
			}
			_, err := io.WriteString(conn, tlsRegister(conn, 1, ""))
			if test.valid {
				if err != nil {
					t.Fatal(err)
				}
				checkResponse(t, readTLSMessage(t, bufio.NewReader(conn)), 401)
				return
			}
			var b [1]byte
			n, err := conn.Read(b[:])
			var ne net.Error
			if n != 0 || err == nil || errors.As(err, &ne) && ne.Timeout() {
				t.Fatalf("invalid handset was not rejected: read %d bytes, %v", n, err)
			}
		})
	}
}
