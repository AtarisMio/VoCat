package endpoint

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/icholy/digest"
)

var secondPass = rand.Text()

type sharedHandset struct {
	t        *testing.T
	conn     *tls.Conn
	reader   *bufio.Reader
	sequence int
	sipTLS   bool // model a client using sip: with an explicit TLS transport
}

func sharedConfig(t *testing.T) (Config, *tls.Config) {
	t.Helper()
	ca := newTestCertificate(t, nil, 1, 0)
	srv := newTestCertificate(t, &ca, 2, x509.ExtKeyUsageServerAuth)
	client := newTestCertificate(t, &ca, 3, x509.ExtKeyUsageClientAuth)
	roots := x509.NewCertPool()
	roots.AddCert(ca.cert)
	v, err := (Config{Extension: "1002", Password: secondPass}).Verifier()
	if err != nil {
		t.Fatal(err)
	}
	return Config{Listen: netip.MustParseAddrPort("127.0.0.1:0"), Allowed: netip.MustParsePrefix("127.0.0.1/32"), Extension: "1001", Password: testPassword, Additional: map[string]string{"1002": v}, TLS: testTLSFiles(t, srv, ca)}, &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", Certificates: []tls.Certificate{client.pair}}
}

func sharedPhone(t *testing.T, e *Endpoint, cfg *tls.Config) *sharedHandset {
	t.Helper()
	conn := testTLSPhone(t, e.address, cfg)
	return &sharedHandset{t: t, conn: conn, reader: bufio.NewReader(conn)}
}

func (p *sharedHandset) send(msg string) {
	p.t.Helper()
	if _, err := io.WriteString(p.conn, msg); err != nil {
		p.t.Fatal(err)
	}
}
func (p *sharedHandset) read() string {
	p.t.Helper()
	return readTLSMessage(p.t, p.reader)
}
func (p *sharedHandset) register(ext, auth string, remove bool) string {
	p.t.Helper()
	p.sequence++
	req := strings.ReplaceAll(tlsRegister(p.conn, p.sequence, ""), "sip:1001@", "sip:"+ext+"@")
	// Both accounts use the same opaque contact on one TLS connection.
	req = strings.Replace(req, "sips:1001@", "sips:shared-phone@", 1)
	if p.sipTLS {
		req = strings.Replace(req, "sips:shared-phone@example.invalid:5061", "sip:shared-phone@example.invalid:5061;transport=tls", 1)
	}
	if remove {
		req = strings.Replace(req, "Expires: 60", "Expires: 0", 1)
	}
	p.send(strings.Replace(req, "Content-Length:", auth+"Content-Length:", 1))
	return p.read()
}
func authFor(t *testing.T, challenge, ext, password, method, uri string) string {
	t.Helper()
	ch, err := digest.ParseChallenge(header(challenge, "WWW-Authenticate"))
	if err != nil {
		t.Fatal(err)
	}
	value, err := digest.Digest(ch, digest.Options{Method: method, URI: uri, Username: ext, Password: password, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	return "Authorization: " + value.String() + "\r\n"
}
func (p *sharedHandset) bind(ext, pass string, remove bool) {
	p.t.Helper()
	challenge := p.register(ext, "", remove)
	checkResponse(p.t, challenge, 401)
	auth := authFor(p.t, challenge, ext, pass, "REGISTER", "sip:127.0.0.1")
	checkResponse(p.t, p.register(ext, auth, remove), 200)
}

func TestSharedTLSMultiExtension(t *testing.T) {
	t.Run("SIPS", func(t *testing.T) { testSharedTLSMultiExtension(t, false) })
	t.Run("SIP over TLS", func(t *testing.T) { testSharedTLSMultiExtension(t, true) })
}

func testSharedTLSMultiExtension(t *testing.T, sipTLS bool) {
	cfg, client := sharedConfig(t)
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := sharedPhone(t, e, client)
	p.sipTLS = sipTLS
	p.bind("1001", testPassword, false)
	checkResponse(t, p.register("1003", "", false), 403)
	challenge := p.register("1002", "", false)
	checkResponse(t, challenge, 401)
	checkResponse(t, p.register("1002", authFor(t, challenge, "1002", testPassword, "REGISTER", "sip:127.0.0.1"), false), 401)
	checkResponse(t, p.register("1001", authFor(t, challenge, "1001", testPassword, "REGISTER", "sip:127.0.0.1"), true), 401)
	if _, ok := e.LookupExtension("1002"); ok {
		t.Fatal("registered with primary credentials")
	}
	p.bind("1002", secondPass, false)
	primary, ok := e.Lookup()
	secondary, ok2 := e.LookupExtension("1002")
	if !ok || !ok2 || primary == secondary || primary.flow != secondary.flow {
		t.Fatal("two distinct registrations on the same connection required")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() { _, err := e.Dial(ctx, secondary, "12345", []byte("offer")); result <- err }()
	invite := p.read()
	scheme, param := "sips", ""
	if sipTLS {
		scheme, param = "sip", ";transport=tls"
	}
	wantTarget := fmt.Sprintf("INVITE %s:shared-phone@%s%s SIP/2.0", scheme, p.conn.LocalAddr(), param)
	wantContact := fmt.Sprintf("<%s:1002@%s:%d%s>", scheme, e.hostname, e.address.Port(), param)
	if !strings.HasPrefix(invite, wantTarget) || !strings.Contains(header(invite, "To"), "sip:1002@") || header(invite, "Contact") != wantContact {
		t.Fatal("wrong extension or contact in handset INVITE")
	}
	p.send(fmt.Sprintf("SIP/2.0 486 Busy Here\r\nVia: %s\r\nFrom: %s\r\nTo: %s;tag=phone\r\nCall-ID: %s\r\nCSeq: %s\r\nContent-Length: 0\r\n\r\n", header(invite, "Via"), header(invite, "From"), header(invite, "To"), header(invite, "Call-ID"), header(invite, "CSeq")))
	if !strings.HasPrefix(p.read(), "ACK ") || <-result == nil {
		t.Fatal("unexpected INVITE status")
	}
	p.bind("1002", secondPass, true)
	if _, ok := e.LookupExtension("1002"); ok {
		t.Fatal("secondary remained registered")
	}
	if got, ok := e.Lookup(); !ok || got != primary {
		t.Fatal("primary registration lost")
	}
	p.bind("1002", secondPass, false)
	fresh, ok := e.LookupExtension("1002")
	if !ok || fresh == secondary {
		t.Fatal("re-registration revived a retired binding")
	}
	p.bind("1002", secondPass, false)
	if refreshed, ok := e.LookupExtension("1002"); !ok || refreshed != fresh {
		t.Fatal("routine refresh invalidated a live binding")
	}
	if _, err := e.Dial(ctx, secondary, "12345", []byte("offer")); err == nil {
		t.Fatal("stale binding accepted")
	}
}

func TestDisablePrimaryKeepsSecondary(t *testing.T) {
	cfg, client := sharedConfig(t)
	cfg.DisablePrimary = true
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := sharedPhone(t, e, client)
	checkResponse(t, p.register("1001", "", false), 403)
	p.bind("1002", secondPass, false)
	if _, ok := e.Lookup(); ok {
		t.Fatal("disabled primary resolved")
	}
	if _, ok := e.LookupExtension("1002"); !ok {
		t.Fatal("secondary missing")
	}
}

func TestReplaceAccountsPreservesUnchangedBindings(t *testing.T) {
	cfg, client := sharedConfig(t)
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := sharedPhone(t, e, client)
	p.bind("1001", testPassword, false)
	p.bind("1002", secondPass, false)
	primary, _ := e.Lookup()
	secondary, _ := e.LookupExtension("1002")
	primaryChallenge := p.register("1001", "", false)
	secondaryChallenge := p.register("1002", "", false)

	invalid := Config{Extension: "1001", Password: testPassword, Additional: map[string]string{"1002": "invalid"}}
	if err := e.ReplaceAccounts(invalid); err == nil {
		t.Fatal("accepted a malformed update")
	}
	if got, ok := e.LookupExtension("1002"); !ok || got != secondary {
		t.Fatal("failed update lost the secondary binding")
	}
	newPassword := rand.Text()
	updated, err := (Config{Extension: "1002", Password: newPassword}).Verifier()
	if err != nil {
		t.Fatal(err)
	}
	next := Config{Extension: "1001", Password: testPassword, Additional: map[string]string{"1002": updated}}
	if err := e.ReplaceAccounts(next); err != nil {
		t.Fatal(err)
	}
	delete(next.Additional, "1002")
	if _, ok := e.LookupExtension("1002"); ok {
		t.Fatal("password change did not invalidate the secondary registration")
	}
	if got, ok := e.Lookup(); !ok || got != primary {
		t.Fatal("unchanged primary registration was lost")
	}
	checkResponse(t, p.register("1001", authFor(t, primaryChallenge, "1001", testPassword, "REGISTER", "sip:127.0.0.1"), false), 200)
	checkResponse(t, p.register("1002", authFor(t, secondaryChallenge, "1002", newPassword, "REGISTER", "sip:127.0.0.1"), false), 401)
	challenge := p.register("1002", "", false)
	checkResponse(t, p.register("1002", authFor(t, challenge, "1002", secondPass, "REGISTER", "sip:127.0.0.1"), false), 401)
	p.bind("1002", newPassword, false)
	current, ok := e.LookupExtension("1002")
	if !ok || current == secondary || current.flow != primary.flow {
		t.Fatal("could not register the changed account on the original TLS flow")
	}

	if err := e.ReplaceAccounts(Config{Extension: "1002", DigestHA1: updated}); err != nil {
		t.Fatal(err)
	}
	if got, ok := e.Lookup(); !ok || got != current {
		t.Fatal("switching primary lost an unchanged registration")
	}
	checkResponse(t, p.register("1001", "", false), 403)
	if _, ok := e.LookupExtension("1001"); ok {
		t.Fatal("removed account retained a registration")
	}
	if err := e.ReplaceAccounts(Config{Extension: "1002", DigestHA1: updated, DisablePrimary: true}); err != nil {
		t.Fatal(err)
	}
	checkResponse(t, p.register("1002", "", false), 403)
	if _, ok := e.Lookup(); ok {
		t.Fatal("disabled primary retained a registration")
	}
}
