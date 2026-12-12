package endpoint

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/emiago/sipgo/sip"
)

func TestMutualTLSAuthenticatesAndReusesRegistrationConnection(t *testing.T) {
	t.Run("lan", func(t *testing.T) { testMutualTLSRegistration(t, false) })
	t.Run("public-mtls", func(t *testing.T) { testMutualTLSRegistration(t, true) })
}

func testMutualTLSRegistration(t *testing.T, public bool) {
	ca := newTestCertificate(t, nil, 1, 0)
	server := newTestCertificate(t, &ca, 2, x509.ExtKeyUsageServerAuth)
	trusted := newTestCertificate(t, &ca, 3, x509.ExtKeyUsageClientAuth)
	untrustedCA := newTestCertificate(t, nil, 4, 0)
	untrusted := newTestCertificate(t, &untrustedCA, 5, x509.ExtKeyUsageClientAuth)
	settings := testTLSFiles(t, server, ca)
	serverName := "127.0.0.1"
	if public {
		serverName = "sip.example.test"
		settings.ServerName = serverName
	}
	e, err := Start(t.Context(), Config{
		Listen: netip.MustParseAddrPort("127.0.0.1:0"), Allowed: netip.MustParsePrefix("127.0.0.1/32"),
		Extension: "1001", Password: testPassword, TLS: settings, PublicMTLS: public,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !e.Secure() {
		t.Fatal("endpoint did not report TLS")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	for _, test := range []struct {
		name string
		cert *testCertificate
	}{
		{name: "no certificate"}, {name: "untrusted certificate", cert: &untrusted},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, ServerName: serverName}
			if test.cert != nil {
				// Present even if the server's CA list does not name the issuer.
				cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
					return &test.cert.pair, nil
				}
			}
			conn := testTLSPhone(t, e.address, cfg)
			_, _ = io.WriteString(conn, tlsRegister(conn, 1, ""))
			var first [1]byte
			n, err := conn.Read(first[:])
			if n != 0 || err == nil {
				t.Fatalf("server accepted an unauthenticated client: %d bytes, %v", n, err)
			}
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				t.Fatalf("server left the unauthorized connection open: %v", err)
			}
		})
	}

	// A TCP/TLS-only endpoint leaves the corresponding UDP port free.
	udp, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(e.address))
	if err != nil {
		t.Fatalf("TLS unexpectedly opened UDP: %v", err)
	}
	_ = udp.Close()

	phone := testTLSPhone(t, e.address, &tls.Config{
		RootCAs: roots, MinVersion: tls.VersionTLS13, ServerName: serverName,
		Certificates: []tls.Certificate{trusted.pair},
	})
	reader := bufio.NewReader(phone)
	if _, err = io.WriteString(phone, tlsRegister(phone, 1, "")); err != nil {
		t.Fatal(err)
	}
	challenge := readTLSMessage(t, reader)
	checkResponse(t, challenge, 401)
	if _, err = io.WriteString(phone, tlsRegister(phone, 2, credentials(t, challenge, testPassword))); err != nil {
		t.Fatal(err)
	}
	checkResponse(t, readTLSMessage(t, reader), 200)
	binding, ok := e.Lookup()
	if !ok || binding.peer.String() != phone.LocalAddr().String() {
		t.Fatalf("invalid registered binding %+v", binding)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	type dialResult struct {
		dialog *Dialog
		err    error
	}
	result := make(chan dialResult, 1)
	go func() {
		dialog, err := e.Dial(ctx, binding, TestCaller, []byte("offer"))
		result <- dialResult{dialog, err}
	}()
	invite := readTLSMessage(t, reader)
	if public {
		hostPort := fmt.Sprintf("%s:%d", settings.ServerName, e.address.Port())
		for _, h := range []string{"Via", "Contact"} {
			if !strings.Contains(header(invite, h), hostPort) {
				t.Errorf("missing public SIP address in %s: %s", h, header(invite, h))
			}
		}
		for _, h := range []string{"From", "To"} {
			if !strings.Contains(header(invite, h), "@"+settings.ServerName) {
				t.Errorf("missing public SIP name in %s: %s", h, header(invite, h))
			}
		}
	}
	if !strings.HasPrefix(invite, "INVITE sips:1001@"+phone.LocalAddr().String()+" ") || !strings.HasPrefix(header(invite, "Via"), "SIP/2.0/TLS ") {
		t.Fatal("expected an INVITE over the handset's existing TLS connection")
	}
	if !strings.Contains(header(invite, "From"), "<sip:"+TestCaller+"@") {
		t.Fatal("the test INVITE did not preserve its local caller identity")
	}
	response := fmt.Sprintf("SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s;tag=remote\r\nCall-ID: %s\r\nCSeq: %s\r\nContent-Type: application/sdp\r\nContent-Length: 6\r\n\r\nanswer",
		header(invite, "Via"), header(invite, "From"), header(invite, "To"), header(invite, "Call-ID"), header(invite, "CSeq"))
	if public {
		// A handset behind NAT may supply unreachable or unrelated route targets.
		response = strings.Replace(response, "Content-Type:", "Record-Route: <sips:192.0.2.7:5061;lr>\r\nContact: <sips:1001@192.0.2.8:5061>\r\nContent-Type:", 1)
	}
	if _, err = io.WriteString(phone, response); err != nil {
		t.Fatal(err)
	}
	if ack := readTLSMessage(t, reader); !strings.HasPrefix(ack, "ACK sips:1001@"+phone.LocalAddr().String()+" ") || header(ack, "Route") != "" {
		t.Fatal("TLS INVITE answer did not receive an ACK")
	}
	var dialog *Dialog
	select {
	case call := <-result:
		if call.err != nil || string(call.dialog.SDP) != "answer" {
			t.Fatalf("expected handset answer, got %v", call.err)
		}
		dialog = call.dialog
	case <-ctx.Done():
		t.Fatal("handset response was not processed")
	}
	if err := phone.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dialog.Done():
	case <-ctx.Done():
		t.Fatal("closing the TLS flow did not close its dialog")
	}
	if _, exists := e.Lookup(); exists {
		t.Fatal("registration survived its TLS flow")
	}
	if _, err = e.Dial(ctx, binding, "", []byte("offer")); err == nil {
		t.Fatal("a closed registration accepted another INVITE")
	}
}

func TestMutualTLSRequiresClientCA(t *testing.T) {
	ca := newTestCertificate(t, nil, 1, 0)
	server := newTestCertificate(t, &ca, 2, x509.ExtKeyUsageServerAuth)
	settings := testTLSFiles(t, server, ca)
	settings.ClientCAFile = ""
	_, err := Start(t.Context(), Config{
		Listen: netip.MustParseAddrPort("127.0.0.1:0"), Allowed: netip.MustParsePrefix("127.0.0.1/32"),
		Extension: "1001", Password: testPassword, TLS: settings,
	}, nil)
	if err == nil {
		t.Fatal("TLS endpoint started without trusted client roots")
	}
}

func TestServerTLSRequiresDigestAndClosesHandsetsBeforeRebind(t *testing.T) {
	ca := newTestCertificate(t, nil, 1, 0)
	server := newTestCertificate(t, &ca, 2, x509.ExtKeyUsageServerAuth)
	settings := testTLSFiles(t, server, ca)
	settings.ClientCAFile = ""
	settings.DisableClientAuth = true
	settings.ServerName = "wrong.example"
	if err := settings.Validate(); err == nil {
		t.Fatal("server-only TLS ignored certificate hostname mismatch")
	}
	settings.ServerName = "127.0.0.1"
	if err := settings.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Listen: netip.MustParseAddrPort("127.0.0.1:0"), Allowed: netip.MustParsePrefix("127.0.0.1/32"),
		Extension: "1001", Password: testPassword, TLS: settings,
	}
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !e.Secure() {
		t.Fatal("server-only TLS reported an insecure transport")
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	phone := testTLSPhone(t, e.address, &tls.Config{
		RootCAs: roots, MinVersion: tls.VersionTLS12, ServerName: settings.ServerName,
	})
	reader := bufio.NewReader(phone)
	if _, err := io.WriteString(phone, tlsRegister(phone, 1, "")); err != nil {
		t.Fatal(err)
	}
	challenge := readTLSMessage(t, reader)
	checkResponse(t, challenge, 401)
	if _, ok := e.Lookup(); ok {
		t.Fatal("server-only TLS allowed an unauthenticated registration")
	}
	if _, err := io.WriteString(phone, tlsRegister(phone, 2, credentials(t, challenge, testPassword))); err != nil {
		t.Fatal(err)
	}
	checkResponse(t, readTLSMessage(t, reader), 200)
	binding, ok := e.Lookup()
	if !ok || binding.flow == nil || !binding.flow.registered.Load() {
		t.Fatal("expected a Digest-authenticated TLS connection")
	}

	// A second handset is idle in the middle of its TLS handshake.
	idle, err := net.DialTimeout("tcp4", e.address.String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	if _, err := idle.Write([]byte{0x16}); err != nil {
		t.Fatal(err)
	}
	go e.Close()
	select {
	case <-e.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("endpoint failed to close with an idle connection")
	}
	e.Close()
	if _, ok := e.Lookup(); ok {
		t.Fatal("registration survived endpoint shutdown")
	}
	select {
	case <-binding.flow.done:
	default:
		t.Fatal("endpoint finished before closing its TLS flow")
	}
	if err := idle.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := idle.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("idle connection not closed: %v", err)
	}
	cfg.Listen = e.address
	cfg.TLS = testTLSFiles(t, server, ca)
	replacement, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatalf("failed to rebind using mutual TLS: %v", err)
	}
	replacement.Close()
}

func TestSIPTLSLoadsRenewedCertificate(t *testing.T) {
	ca := newTestCertificate(t, nil, 1, 0)
	original := newTestCertificate(t, &ca, 2, x509.ExtKeyUsageServerAuth)
	renewed := newTestCertificate(t, &ca, 3, x509.ExtKeyUsageServerAuth)
	settings := testTLSFiles(t, original, ca)
	settings.ServerName = "127.0.0.1"
	config, err := settings.serverConfig()
	if err != nil {
		t.Fatal(err)
	}
	readSerial := func(want int64) {
		t.Helper()
		certificate, err := config.GetCertificate(&tls.ClientHelloInfo{})
		if err != nil || certificate.Leaf.SerialNumber.Int64() != want {
			t.Fatalf("expected certificate serial %d, got %v", want, err)
		}
	}
	readSerial(2)
	writeTLSCertificate(t, settings, renewed)
	readSerial(3)
}

func TestSIPTLSDoesNotOpenNewHandsetConnection(t *testing.T) {
	ca := newTestCertificate(t, nil, 1, 0)
	server := newTestCertificate(t, &ca, 2, x509.ExtKeyUsageServerAuth)
	e, err := Start(t.Context(), Config{
		Listen: netip.MustParseAddrPort("127.0.0.1:0"), Allowed: netip.MustParsePrefix("127.0.0.1/32"),
		Extension: "1001", Password: testPassword, TLS: testTLSFiles(t, server, ca),
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	peer, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	target := peer.Addr().(*net.TCPAddr).AddrPort()
	req := sip.NewRequest(sip.INVITE, e.remoteURI(target, "1001", false))
	e.addressRequest(req, target)
	if _, err := e.client.TransactionRequest(t.Context(), req); !errors.Is(err, errNoRegisteredTLSFlow) {
		t.Fatalf("expected TLS flow-only transport error, got %v", err)
	}
}

type testCertificate struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pair tls.Certificate
}

func newTestCertificate(t *testing.T, issuer *testCertificate, serial int64, usage x509.ExtKeyUsage) testCertificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: fmt.Sprintf("test-cert-%d", serial)},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature,
	}
	parent, signer := cert, key
	if issuer == nil {
		cert.IsCA = true
		cert.KeyUsage |= x509.KeyUsageCertSign
	} else {
		parent, signer = issuer.cert, issuer.key
		cert.ExtKeyUsage = []x509.ExtKeyUsage{usage}
		if usage == x509.ExtKeyUsageServerAuth {
			cert.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
			cert.DNSNames = []string{"sip.example.test"}
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCertificate{cert: parsed, key: key, pair: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: parsed}}
}

func testTLSFiles(t *testing.T, server, ca testCertificate) *TLSConfig {
	t.Helper()
	directory := t.TempDir()
	settings := &TLSConfig{
		CertFile: filepath.Join(directory, "server.pem"), KeyFile: filepath.Join(directory, "server.key"),
		ClientCAFile: filepath.Join(directory, "client-ca.pem"),
	}
	if err := os.WriteFile(settings.ClientCAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	writeTLSCertificate(t, settings, server)
	return settings
}

func writeTLSCertificate(t *testing.T, settings *TLSConfig, server testCertificate) {
	t.Helper()
	key, err := x509.MarshalPKCS8PrivateKey(server.key)
	if err != nil {
		t.Fatal(err)
	}
	for path, file := range map[string]*pem.Block{
		settings.CertFile: {Type: "CERTIFICATE", Bytes: server.cert.Raw},
		settings.KeyFile:  {Type: "PRIVATE KEY", Bytes: key},
	} {
		if err := os.WriteFile(path, pem.EncodeToMemory(file), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func testTLSPhone(t *testing.T, address netip.AddrPort, cfg *tls.Config) *tls.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", address.String(), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err = conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return tls.Client(conn, cfg)
}

func tlsRegister(conn net.Conn, cseq int, auth string) string {
	return fmt.Sprintf("REGISTER sip:127.0.0.1 SIP/2.0\r\nVia: SIP/2.0/TLS %s;branch=z9hG4bK-reg%d;rport\r\nFrom: <sip:1001@127.0.0.1>;tag=phone\r\nTo: <sip:1001@127.0.0.1>\r\nCall-ID: test-register\r\nCSeq: %d REGISTER\r\nContact: <sips:1001@example.invalid:5061>\r\nExpires: 60\r\n%sContent-Length: 0\r\n\r\n", conn.LocalAddr(), cseq, cseq, auth)
}

func readTLSMessage(t *testing.T, reader *bufio.Reader) string {
	t.Helper()
	var message strings.Builder
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		message.WriteString(line)
		if line == "\r\n" {
			break
		}
	}
	length, err := strconv.Atoi(header(message.String(), "Content-Length"))
	if err != nil || length < 0 || length > 65536 {
		t.Fatal("invalid SIP Content-Length")
	}
	body := make([]byte, length)
	if _, err = io.ReadFull(reader, body); err != nil {
		t.Fatal(err)
	}
	message.Write(body)
	return message.String()
}
