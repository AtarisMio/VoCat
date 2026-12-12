package endpoint

import (
	"bufio"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func certPEM(cert testCertificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.cert.Raw}))
}

func keyPEM(t *testing.T, cert testCertificate) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(cert.key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestSIPTLSOverridesAndMountedRenewal(t *testing.T) {
	mounted := newTestCertificate(t, nil, 1, 0)
	original := newTestCertificate(t, &mounted, 2, x509.ExtKeyUsageServerAuth)
	renewed := newTestCertificate(t, &mounted, 3, x509.ExtKeyUsageServerAuth)
	settings := testTLSFiles(t, original, mounted)
	settings.ServerName = "127.0.0.1"
	serverCA := newTestCertificate(t, nil, 4, 0)
	override := newTestCertificate(t, &serverCA, 5, x509.ExtKeyUsageServerAuth)
	clientCA := newTestCertificate(t, nil, 6, 0)
	secondCA := newTestCertificate(t, nil, 7, 0)
	phone := newTestCertificate(t, &clientCA, 8, x509.ExtKeyUsageClientAuth)
	settings.ClientCAPEM = certPEM(clientCA) + certPEM(secondCA)
	metadata := func(want testCertificate) {
		t.Helper()
		leaf, cas, err := settings.Certificates()
		if err != nil || !leaf.Equal(want.cert) || len(cas) != 2 || !cas[0].Equal(clientCA.cert) || !cas[1].Equal(secondCA.cert) {
			t.Fatalf("wrong effective credentials: %v", err)
		}
	}
	metadata(original)
	cfg, err := settings.serverConfig()
	if err != nil {
		t.Fatal(err)
	}
	writeTLSCertificate(t, settings, renewed)
	metadata(renewed)
	if pair, err := cfg.GetCertificate(nil); err != nil || !pair.Leaf.Equal(renewed.cert) {
		t.Fatalf("client CA override blocked mounted server renewal: %v", err)
	}
	settings.ServerCertPEM = certPEM(override) + certPEM(serverCA)
	settings.ServerKeyPEM = keyPEM(t, override)
	metadata(override)
	if encoded, err := json.Marshal(settings); err != nil || strings.Contains(string(encoded), "BEGIN ") || strings.Contains(string(encoded), "PEM") {
		t.Fatal("TLSConfig JSON must omit PEM data")
	}

	e, err := Start(t.Context(), Config{
		Listen: netip.MustParseAddrPort("127.0.0.1:0"), Allowed: netip.MustParsePrefix("127.0.0.1/32"),
		Extension: "1001", Password: testPassword, TLS: settings,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	roots := x509.NewCertPool()
	roots.AddCert(serverCA.cert)
	conn := testTLSPhone(t, e.address, &tls.Config{
		RootCAs: roots, ServerName: settings.ServerName, Certificates: []tls.Certificate{phone.pair},
	})
	if _, err = io.WriteString(conn, tlsRegister(conn, 1, "")); err != nil {
		t.Fatal(err)
	}
	checkResponse(t, readTLSMessage(t, bufio.NewReader(conn)), 401)
	peer := conn.ConnectionState().PeerCertificates
	if len(peer) != 2 || !peer[0].Equal(override.cert) || !peer[1].Equal(serverCA.cert) {
		t.Fatal("listener did not send the uploaded server chain")
	}
}

func TestSIPTLSRejectsInvalidOverrides(t *testing.T) {
	ca := newTestCertificate(t, nil, 1, 0)
	server := newTestCertificate(t, &ca, 2, x509.ExtKeyUsageServerAuth)
	other := newTestCertificate(t, nil, 3, 0)
	settings := testTLSFiles(t, server, ca)
	settings.ServerCertPEM, settings.ServerKeyPEM = certPEM(server), keyPEM(t, server)
	settings.ClientCAPEM = certPEM(ca)
	// Keep the public key and issuer unchanged to isolate each constraint.
	reissue := func(cert testCertificate, modify func(*x509.Certificate)) string {
		t.Helper()
		template := *cert.cert
		modify(&template)
		der, err := x509.CreateCertificate(rand.Reader, &template, ca.cert, &cert.key.PublicKey, ca.key)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	}
	expired := func(c *x509.Certificate) { c.NotAfter = time.Now().Add(-time.Minute) }
	future := func(c *x509.Certificate) { c.NotBefore = time.Now().Add(time.Minute) }
	clientOnly := func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} }
	serverOnly := func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} }
	// The server can be configured before the client roots are present.
	intermediate := reissue(other, serverOnly)
	leaf := newTestCertificate(t, &other, 4, x509.ExtKeyUsageServerAuth)
	valid := TLSConfig{ServerCertPEM: certPEM(leaf) + intermediate + certPEM(ca), ServerKeyPEM: keyPEM(t, leaf)}
	if _, err := valid.ServerCertificate(); err != nil {
		t.Fatalf("valid intermediate rejected: %v", err)
	}
	for name, change := range map[string]func(*TLSConfig){
		"missing certificate":     func(s *TLSConfig) { s.ServerCertPEM = "" },
		"missing key":             func(s *TLSConfig) { s.ServerKeyPEM = "" },
		"different key":           func(s *TLSConfig) { s.ServerKeyPEM = keyPEM(t, ca) },
		"multiple keys":           func(s *TLSConfig) { s.ServerKeyPEM += s.ServerKeyPEM },
		"unexpected key suffix":   func(s *TLSConfig) { s.ServerKeyPEM += "text" },
		"invalid prefix":          func(s *TLSConfig) { s.ServerCertPEM = "garbage\n" + s.ServerCertPEM },
		"mixed bundle":            func(s *TLSConfig) { s.ServerCertPEM += s.ServerKeyPEM },
		"wrong server name":       func(s *TLSConfig) { s.ServerName = "wrong.example" },
		"CA as leaf":              func(s *TLSConfig) { s.ServerCertPEM, s.ServerKeyPEM = certPEM(ca), keyPEM(t, ca) },
		"expired server":          func(s *TLSConfig) { s.ServerCertPEM = reissue(server, expired) },
		"future server":           func(s *TLSConfig) { s.ServerCertPEM = reissue(server, future) },
		"client-only server":      func(s *TLSConfig) { s.ServerCertPEM = reissue(server, clientOnly) },
		"wrong issuer":            func(s *TLSConfig) { s.ServerCertPEM += certPEM(other) },
		"extra issuer":            func(s *TLSConfig) { s.ServerCertPEM += certPEM(other) + certPEM(ca) },
		"expired issuer":          func(s *TLSConfig) { s.ServerCertPEM += reissue(ca, expired) },
		"client-only issuer":      func(s *TLSConfig) { s.ServerCertPEM += reissue(ca, clientOnly) },
		"CA contains private key": func(s *TLSConfig) { s.ClientCAPEM += s.ServerKeyPEM },
		"CA contains leaf":        func(s *TLSConfig) { s.ClientCAPEM += s.ServerCertPEM },
		"malformed first CA":      func(s *TLSConfig) { s.ClientCAPEM = "-----BEGIN CERTIFICATE-----\ninvalid\n" + s.ClientCAPEM },
		"expired CA":              func(s *TLSConfig) { s.ClientCAPEM = reissue(ca, expired) },
		"future CA":               func(s *TLSConfig) { s.ClientCAPEM = reissue(ca, future) },
		"server-only CA":          func(s *TLSConfig) { s.ClientCAPEM = reissue(ca, serverOnly) },
		"non-signing CA": func(s *TLSConfig) {
			s.ClientCAPEM = reissue(ca, func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageDigitalSignature })
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := *settings
			change(&bad)
			if err := bad.Validate(); err == nil {
				t.Fatal("invalid override accepted despite valid fallback files")
			}
			bad.DisableClientAuth = true
			if _, _, err := bad.Certificates(); err == nil {
				t.Fatal("invalid override accepted with mTLS disabled")
			}
		})
	}
}
