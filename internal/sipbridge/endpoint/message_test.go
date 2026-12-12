package endpoint

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func messagePhone(t *testing.T) (*Endpoint, *sharedHandset, string) {
	t.Helper()
	cfg, client := sharedConfig(t)
	thirdPass := rand.Text()
	v, err := (Config{Extension: "1003", Password: thirdPass}).Verifier()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Additional["1003"] = v
	cfg.TLS.ServerName = "sip.example.test"
	client.ServerName = cfg.TLS.ServerName
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	return e, sharedPhone(t, e, client), thirdPass
}

// Use distinct, opaque Contact users on one connection. The Contact host
// deliberately does not resolve and must never determine the destination.
func (p *sharedHandset) bindMessage(ext, password, contact string) {
	p.t.Helper()
	register := func(auth string) string {
		p.sequence++
		raw := strings.ReplaceAll(tlsRegister(p.conn, p.sequence, auth), "sip:1001@", "sip:"+ext+"@")
		p.send(strings.Replace(raw, "sips:1001@example.invalid:5061", contact, 1))
		return p.read()
	}
	challenge := register("")
	checkResponse(p.t, challenge, 401)
	checkResponse(p.t, register(authFor(p.t, challenge, ext, password, "REGISTER", "sip:127.0.0.1")), 200)
}

func (p *sharedHandset) answerMessage(req, status string) {
	p.t.Helper()
	p.send(fmt.Sprintf("SIP/2.0 %s\r\nVia: %s\r\nFrom: %s\r\nTo: %s;tag=phone\r\nCall-ID: %s\r\nCSeq: %s\r\nContent-Length: 0\r\n\r\n",
		status, header(req, "Via"), header(req, "From"), header(req, "To"), header(req, "Call-ID"), header(req, "CSeq")))
}

func TestSendMessageRoutesSameSenderToThreeTLSAccounts(t *testing.T) {
	e, phone, thirdPass := messagePhone(t)
	phone.bindMessage("1001", testPassword, "sips:alpha@example.invalid")
	phone.bindMessage("1002", secondPass, "sip:bravo@example.invalid;transport=tls")
	phone.bindMessage("1003", thirdPass, "sip:charlie@example.invalid;transport=tls")

	for _, tc := range []struct{ extension, uri, suffix string }{
		{"1002", "sip:bravo", ";transport=tls"},
		{"1003", "sip:charlie", ";transport=tls"},
		{"1001", "sips:alpha", ""},
	} {
		b, ok := e.LookupExtension(tc.extension)
		if !ok {
			t.Fatal("missing registration")
		}
		body := "  测试消息 " + tc.extension + " 📩\r\n续行\n "
		result := make(chan error, 1)
		go func() { result <- e.SendMessage(t.Context(), b, "+12345", body) }()
		req := phone.read()
		want := fmt.Sprintf("MESSAGE %s@%s%s SIP/2.0\r\n", tc.uri, phone.conn.LocalAddr(), tc.suffix)
		if !strings.HasPrefix(req, want) || header(req, "To") != "<sip:"+tc.extension+"@sip.example.test>" ||
			!strings.HasPrefix(header(req, "From"), "<sip:+12345@sip.example.test>;tag=") {
			t.Fatal("message addressed to the wrong sender, account, or Contact")
		}
		_, payload, found := strings.Cut(req, "\r\n\r\n")
		if !found || payload != body || !strings.HasPrefix(header(req, "Content-Type"), "text/plain") {
			t.Fatal("lost or modified UTF-8 message")
		}
		phone.answerMessage(req, "100 Trying")
		phone.answerMessage(req, "200 OK")
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
}

func TestSendMessageRefusesAmbiguousOrStaleBindings(t *testing.T) {
	e, phone, _ := messagePhone(t)
	phone.bindMessage("1001", testPassword, "sips:shared@example.invalid")
	phone.bindMessage("1002", secondPass, "sips:SHARED@example.invalid")
	b, _ := e.LookupExtension("1002")
	checkOffline := func(ctx context.Context) {
		t.Helper()
		if err := e.SendMessage(ctx, b, "Service", "test"); !errors.Is(err, ErrMessageOffline) {
			t.Fatalf("expected no attempt, got %v", err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	checkOffline(ctx)
	phone.bindMessage("1002", secondPass, "sips:unique@example.invalid")
	checkOffline(ctx)
	b, _ = e.LookupExtension("1002")
	cancel()
	checkOffline(ctx)
	// A stray MESSAGE would be read here instead of the REGISTER response.
	phone.bind("1002", secondPass, true)
	checkOffline(t.Context())
}

func TestSendMessageRefusesContactOfUnregisteredAccount(t *testing.T) {
	e, phone, _ := messagePhone(t)
	phone.bindMessage("1002", secondPass, "sip:1001@example.invalid;transport=tls")
	b, _ := e.LookupExtension("1002")
	if e.messageCurrent(b) {
		t.Fatal("Contact belongs to another account")
	}
}

func TestSendMessageClassifiesExplicitTemporaryRejection(t *testing.T) {
	e, phone, _ := messagePhone(t)
	phone.bind("1002", secondPass, false)
	b, _ := e.LookupExtension("1002")
	for _, code := range []string{"480 Temporarily Unavailable", "503 Service Unavailable", "486 Busy Here"} {
		done := make(chan error, 1)
		go func() { done <- e.SendMessage(t.Context(), b, "Example", "body") }()
		phone.answerMessage(phone.read(), code)
		var retry *MessageDeferred
		if !errors.As(<-done, &retry) || retry.Delay < time.Second {
			t.Fatal("temporary failure must pause this account")
		}
	}
}

func TestSendMessageRefusesPlaintext(t *testing.T) {
	e := testEndpoint(t, "127.0.0.1/32")
	defer e.Close()
	phone := testPhone(t, e.address)
	const contact = "<sip:1001@example.invalid>"
	challenge := register(t, phone, 1, 60, contact, "")
	checkResponse(t, register(t, phone, 2, 60, contact, credentials(t, challenge, testPassword)), 200)
	b, ok := e.Lookup()
	if !ok {
		t.Fatal("missing UDP registration")
	}
	if err := e.SendMessage(t.Context(), b, "Service", "test"); err == nil || errors.Is(err, ErrMessageUnconfirmed) {
		t.Fatal("plaintext transport attempted an SMS")
	}
}

func TestSendMessageRejectsUnsafeInputAndDoesNotRetryAfterWrite(t *testing.T) {
	e, phone, _ := messagePhone(t)
	phone.bind("1002", secondPass, false)
	b, _ := e.LookupExtension("1002")
	for _, tc := range []struct{ sender, body string }{
		{"bad\r\nX-Leak: private", "test"}, {"user@private", "test"}, {"", "test"},
		{"Service", ""}, {"Service", "\xffprivate"},
	} {
		err := e.SendMessage(t.Context(), b, tc.sender, tc.body)
		if err == nil || errors.Is(err, ErrMessageOffline) || errors.Is(err, ErrMessageUnconfirmed) || strings.Contains(err.Error(), "private") {
			t.Fatal("invalid input must be permanently rejected without disclosure")
		}
	}
	result := make(chan error, 1)
	go func() { result <- e.SendMessage(t.Context(), b, "vocat-test", "test") }()
	req := phone.read()
	if !strings.Contains(header(req, "From"), "sip:vocat-test@") {
		t.Fatal("lost alphanumeric sender")
	}
	phone.answerMessage(req, "403 private")
	err := <-result
	if err == nil || errors.Is(err, ErrMessageOffline) || errors.Is(err, ErrMessageUnconfirmed) || strings.Contains(err.Error(), "private") {
		t.Fatal("definitive failure should not leak the reason or trigger a retry")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { result <- e.SendMessage(ctx, b, "Service", "test") }()
	phone.read()
	cancel()
	if !errors.Is(<-result, ErrMessageUnconfirmed) {
		t.Fatal("attempted delivery without a response must not retry")
	}
	phone.bind("1002", secondPass, true)
}

func TestMessageRegistrationTimeChangesOnlyOnRebind(t *testing.T) {
	e, phone, _ := messagePhone(t)
	phone.bind("1002", secondPass, false)
	first, ok := e.LookupExtension("1002")
	if !ok || first.RegisteredAt().IsZero() {
		t.Fatal("missing registration time")
	}
	phone.bind("1002", secondPass, false)
	refresh, ok := e.LookupExtension("1002")
	if !ok || !refresh.RegisteredAt().Equal(first.RegisteredAt()) {
		t.Fatal("refresh mistaken for reconnection")
	}
	phone.bind("1002", secondPass, true)
	phone.bind("1002", secondPass, false)
	next, ok := e.LookupExtension("1002")
	if !ok || !next.RegisteredAt().After(first.RegisteredAt()) {
		t.Fatal("reconnect missing")
	}
}
