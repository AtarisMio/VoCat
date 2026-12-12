package endpoint

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/icholy/digest"
)

var testPassword = rand.Text()

func testEndpoint(t *testing.T, allowed string) *Endpoint {
	t.Helper()
	endpoint, err := Start(t.Context(), Config{
		Listen:    netip.MustParseAddrPort("127.0.0.1:0"),
		Allowed:   netip.MustParsePrefix(allowed),
		Extension: "1001",
		Password:  testPassword,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return endpoint
}

func testPhone(t *testing.T, address netip.AddrPort) *net.UDPConn {
	t.Helper()
	conn, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(address))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readPhone(t *testing.T, conn *net.UDPConn) string {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 65535)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	return string(buf[:n])
}

func register(t *testing.T, conn *net.UDPConn, cseq int, expires int, contact string, auth string) string {
	t.Helper()
	via := conn.LocalAddr().String()
	request := fmt.Sprintf("REGISTER sip:127.0.0.1 SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK-reg%d;rport\r\nFrom: <sip:1001@127.0.0.1>;tag=phone\r\nTo: <sip:1001@127.0.0.1>\r\nCall-ID: test-register\r\nCSeq: %d REGISTER\r\nContact: %s\r\nExpires: %d\r\n%sContent-Length: 0\r\n\r\n", via, cseq, cseq, contact, expires, auth)
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatal(err)
	}
	return readPhone(t, conn)
}

func header(message, target string) string {
	for _, line := range strings.Split(message, "\r\n") {
		if name, value, found := strings.Cut(line, ":"); found && strings.EqualFold(name, target) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func checkResponse(t *testing.T, response string, status int) {
	t.Helper()
	if !strings.HasPrefix(response, fmt.Sprintf("SIP/2.0 %d ", status)) {
		t.Fatalf("expected status %d, got %s", status, response)
	}
}

func credentials(t *testing.T, response, password string) string {
	t.Helper()
	challenge, err := digest.ParseChallenge(header(response, "WWW-Authenticate"))
	if err != nil {
		t.Fatal(err)
	}
	value, err := digest.Digest(challenge, digest.Options{
		Method:   "REGISTER",
		URI:      "sip:127.0.0.1",
		Username: "1001",
		Password: password,
		Count:    1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return "Authorization: " + value.String() + "\r\n"
}

func TestRegistrationPinsObservedPeerAndRejectsReplay(t *testing.T) {
	endpoint := testEndpoint(t, "127.0.0.1/32")
	phone := testPhone(t, endpoint.address)
	contact := "<sip:1001@192.0.2.123:5080>"
	challenge := register(t, phone, 1, 60, contact, "")
	checkResponse(t, challenge, 401)
	if _, exists := endpoint.Lookup(); exists {
		t.Fatal("unauthenticated candidate became registered")
	}
	auth := credentials(t, challenge, testPassword)
	checkResponse(t, register(t, phone, 2, 60, contact, auth), 200)
	binding, exists := endpoint.Lookup()
	if !exists || binding.IP.String() != "127.0.0.1" {
		t.Fatalf("expected observed peer, got %+v, exists %v", binding, exists)
	}
	if got := binding.peer.String(); got != phone.LocalAddr().String() {
		t.Fatalf("expected observed peer port %s, got %s", phone.LocalAddr(), got)
	}
	checkResponse(t, register(t, phone, 3, 0, "*", auth), 401)
	if _, exists := endpoint.Lookup(); !exists {
		t.Fatal("replayed auth removed the binding")
	}
	challenge = register(t, phone, 4, 0, "*", "")
	checkResponse(t, challenge, 401)
	checkResponse(t, register(t, phone, 5, 0, "*", credentials(t, challenge, testPassword)), 200)
	if _, exists := endpoint.Lookup(); exists {
		t.Fatal("binding survived authenticated removal")
	}
}

func TestRegistrationRequiresAllowedSourceAndPassword(t *testing.T) {
	t.Run("outside LAN", func(t *testing.T) {
		endpoint := testEndpoint(t, "192.0.2.0/24")
		phone := testPhone(t, endpoint.address)
		checkResponse(t, register(t, phone, 1, 60, "<sip:1001@192.0.2.123>", ""), 403)
	})
	t.Run("bad password", func(t *testing.T) {
		endpoint := testEndpoint(t, "127.0.0.1/32")
		phone := testPhone(t, endpoint.address)
		contact := "<sip:1001@127.0.0.1>"
		challenge := register(t, phone, 1, 60, contact, "")
		checkResponse(t, challenge, 401)
		checkResponse(t, register(t, phone, 2, 60, contact, credentials(t, challenge, "wrong")), 401)
		if _, exists := endpoint.Lookup(); exists {
			t.Fatal("invalid password registered")
		}
	})
}

func TestDialPrivatePeerAndRemoteBye(t *testing.T) {
	endpoint := testEndpoint(t, "127.0.0.1/32")
	phone := testPhone(t, endpoint.address)
	contact := "<sip:registration-contact@192.0.2.123:5080>"
	challenge := register(t, phone, 1, 60, contact, "")
	checkResponse(t, challenge, 401)
	checkResponse(t, register(t, phone, 2, 60, contact, credentials(t, challenge, testPassword)), 200)
	binding, exists := endpoint.Lookup()
	if !exists {
		t.Fatal("phone is missing")
	}
	type result struct {
		dialog *Dialog
		err    error
	}
	answered := make(chan result, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	go func() {
		dialog, err := endpoint.Dial(ctx, binding, "+4312345", []byte("local SDP"))
		answered <- result{dialog, err}
	}()

	invite := readPhone(t, phone)
	if !strings.HasPrefix(invite, "INVITE sip:registration-contact@") || !strings.Contains(header(invite, "From"), "+4312345") || !strings.HasSuffix(invite, "\r\n\r\nlocal SDP") {
		t.Fatalf("unexpected INVITE %s", invite)
	}
	remoteTo := header(invite, "To") + ";tag=handset"
	response := fmt.Sprintf("SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: %s\r\nContact: %s\r\nRecord-Route: <sip:outside.invalid;lr>\r\nContent-Type: application/sdp\r\nContent-Length: 9\r\n\r\nphone SDP", header(invite, "Via"), header(invite, "From"), remoteTo, header(invite, "Call-ID"), header(invite, "CSeq"), "<sip:dialog-contact@192.0.2.123:5080>")
	if _, err := phone.Write([]byte(response)); err != nil {
		t.Fatal(err)
	}
	if ack := readPhone(t, phone); !strings.HasPrefix(ack, "ACK sip:dialog-contact@127.0.0.1:") || header(ack, "Route") != "" {
		t.Fatalf("unexpected ACK %s", ack)
	}
	call := <-answered
	if call.err != nil || string(call.dialog.SDP) != "phone SDP" {
		t.Fatalf("unexpected dial result %+v", call)
	}
	bye := fmt.Sprintf("BYE sip:1001@%s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK-bye;rport\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: 2 BYE\r\nContent-Length: 0\r\n\r\n", endpoint.address, phone.LocalAddr(), remoteTo, header(invite, "From"), header(invite, "Call-ID"))
	if _, err := phone.Write([]byte(bye)); err != nil {
		t.Fatal(err)
	}
	checkResponse(t, readPhone(t, phone), 200)
	select {
	case <-call.dialog.Done():
	case <-ctx.Done():
		t.Fatal("remote BYE did not close dialog")
	}
}

func TestCancelAfterProvisionalAndHangupLateAnswer(t *testing.T) {
	e := testEndpoint(t, "127.0.0.1/32")
	phone := testPhone(t, e.address)
	binding := registerPhone(t, e, phone)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	answer := make(chan error, 1)
	go func() {
		_, err := e.Dial(ctx, binding, "", []byte("offer"))
		answer <- err
	}()

	invite := readPhone(t, phone)
	writePhoneResponse(t, phone, invite, "180 Ringing", "", "")
	cancel()

	select {
	case err := <-answer:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("unexpected Dial result %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled Dial waited for a SIP response")
	}

	cancelRequest := readPhone(t, phone)
	if !strings.HasPrefix(cancelRequest, "CANCEL ") {
		t.Fatalf("expected CANCEL, got %s", cancelRequest)
	}
	if header(cancelRequest, "Call-ID") != header(invite, "Call-ID") ||
		header(cancelRequest, "Via") != header(invite, "Via") ||
		header(cancelRequest, "CSeq") != strings.Replace(header(invite, "CSeq"), "INVITE", "CANCEL", 1) {
		t.Fatalf("CANCEL does not match original INVITE %s", cancelRequest)
	}
	writePhoneResponse(t, phone, cancelRequest, "200 OK", "", "")
	writePhoneResponse(t, phone, invite, "200 OK", "application/sdp", "answer")

	ack, bye := readPhone(t, phone), readPhone(t, phone)
	if !strings.HasPrefix(ack, "ACK ") || !strings.HasPrefix(bye, "BYE ") {
		t.Fatalf("late dialog lacked ACK and BYE\n%s\n%s", ack, bye)
	}
	for _, request := range []string{ack, bye} {
		if header(request, "Call-ID") != header(invite, "Call-ID") {
			t.Fatalf("dialog request does not match original INVITE %s", request)
		}
	}
	writePhoneResponse(t, phone, bye, "200 OK", "", "")
}

func TestDeclineIsDistinguishedFromUnavailable(t *testing.T) {
	for _, candidate := range []struct {
		status   string
		declined bool
	}{{"486 Busy Here", true}, {"600 Busy Everywhere", true}, {"603 Decline", true}, {"480 Temporarily Unavailable", false}} {
		t.Run(candidate.status, func(t *testing.T) {
			e := testEndpoint(t, "127.0.0.1/32")
			phone := testPhone(t, e.address)
			binding := registerPhone(t, e, phone)
			answer := make(chan error, 1)
			go func() {
				_, err := e.Dial(t.Context(), binding, "", []byte("offer"))
				answer <- err
			}()
			invite := readPhone(t, phone)
			writePhoneResponse(t, phone, invite, candidate.status, "", "")
			select {
			case err := <-answer:
				if err == nil || errors.Is(err, ErrDeclined) != candidate.declined {
					t.Fatalf("unexpected Dial result %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Dial did not return")
			}
			if ack := readPhone(t, phone); !strings.HasPrefix(ack, "ACK ") {
				t.Fatalf("non-2xx final response lacked ACK: %s", ack)
			}
		})
	}
}

func registerPhone(t *testing.T, e *Endpoint, phone *net.UDPConn) Binding {
	t.Helper()
	contact := "<sip:1001@" + phone.LocalAddr().String() + ">"
	challenge := register(t, phone, 1, 60, contact, "")
	checkResponse(t, challenge, 401)
	checkResponse(t, register(t, phone, 2, 60, contact, credentials(t, challenge, testPassword)), 200)
	binding, exists := e.Lookup()
	if !exists {
		t.Fatal("phone is missing")
	}
	return binding
}

func writePhoneResponse(t *testing.T, phone *net.UDPConn, request, status, contentType, body string) {
	t.Helper()
	to := header(request, "To")
	if !strings.Contains(to, ";tag=") {
		to += ";tag=handset"
	}
	content := ""
	if contentType != "" {
		content = "Content-Type: " + contentType + "\r\n"
	}
	response := fmt.Sprintf("SIP/2.0 %s\r\nVia: %s\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: %s\r\nContact: <sip:1001@%s>\r\n%sContent-Length: %d\r\n\r\n%s",
		status, header(request, "Via"), header(request, "From"), to, header(request, "Call-ID"), header(request, "CSeq"), phone.LocalAddr(), content, len(body), body)
	if _, err := phone.Write([]byte(response)); err != nil {
		t.Fatal(err)
	}
}

var testDigestHA1 = fmt.Sprintf("%x", md5.Sum([]byte("1001:VoCat:"+testPassword)))

func TestVerifierAndUDPListenerReplacement(t *testing.T) {
	e := testEndpoint(t, "127.0.0.1/32")
	phone := testPhone(t, e.address)
	registerPhone(t, e, phone)
	e.Close()
	if _, ok := e.Lookup(); ok {
		t.Fatal("closed UDP endpoint retained a registration")
	}

	cfg := Config{Listen: e.address, Allowed: e.allowed, Extension: "1001", Password: testPassword}
	verifier, err := cfg.Verifier()
	if err != nil || verifier != testDigestHA1 {
		t.Fatalf("failed to derive Digest verifier: %v", err)
	}
	replacement, err := Start(t.Context(), Config{
		Listen: cfg.Listen, Allowed: cfg.Allowed, Extension: cfg.Extension, DigestHA1: verifier,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if _, ok := replacement.Lookup(); ok {
		t.Fatal("registration was transferred across listener replacement")
	}
	registerPhone(t, replacement, phone)
}

func TestRegistrationWithPrecomputedHA1(t *testing.T) {
	e, err := Start(t.Context(), Config{
		Listen:    netip.MustParseAddrPort("127.0.0.1:0"),
		Allowed:   netip.MustParsePrefix("127.0.0.1/32"),
		Extension: "1001",
		DigestHA1: strings.ToUpper(testDigestHA1),
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	phone := testPhone(t, e.address)
	contact := "<sip:1001@127.0.0.1>"
	first := register(t, phone, 1, 60, contact, "")
	checkResponse(t, first, 401)
	second := register(t, phone, 2, 60, contact, credentials(t, first, "incorrect"))
	checkResponse(t, second, 401)
	checkResponse(t, register(t, phone, 3, 60, contact, credentials(t, second, testPassword)), 200)
	if _, ok := e.Lookup(); !ok {
		t.Fatal("valid password did not authenticate against the stored verifier")
	}
}

func TestRejectInvalidDigestCredentialConfiguration(t *testing.T) {
	for _, invalid := range []struct {
		name     string
		verifier string
		password string
	}{
		{name: "missing"},
		{name: "short", verifier: testDigestHA1[:31]},
		{name: "non-hex", verifier: testDigestHA1[:31] + "z"},
		{name: "conflicting", verifier: testDigestHA1, password: testPassword},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			if _, err := Start(t.Context(), Config{
				Listen:    netip.MustParseAddrPort("127.0.0.1:0"),
				Allowed:   netip.MustParsePrefix("127.0.0.1/32"),
				Extension: "1001",
				Password:  invalid.password,
				DigestHA1: invalid.verifier,
			}, nil); err == nil {
				t.Fatal("invalid credential configuration was accepted")
			}
		})
	}
}
