package endpoint

import (
	"context"
	"fmt"
	"net/netip"
	"strings"
	"testing"
	"time"

	"vocat/internal/sipbridge/media"

	"github.com/emiago/sipgo/sip"
)

const dialURI = "sip:5550100@127.0.0.1"

func (p *sharedHandset) request(method, ext, to, auth string, seq int) {
	p.t.Helper()
	p.requestSDP(method, ext, to, auth, seq, "offer")
}

func (p *sharedHandset) requestSDP(method, ext, to, auth string, seq int, offer string) {
	p.t.Helper()
	body, ct := "", ""
	if method == "INVITE" {
		body, ct = offer, "Content-Type: application/sdp\r\n"
	}
	if to == "" {
		to = "<" + dialURI + ">"
	}
	branch := method
	if method == "CANCEL" {
		branch = "INVITE"
	}
	p.sendRequest(method, dialURI, ext, to, seq, branch, auth, ct, body)
}

func (p *sharedHandset) sendRequest(method, target, ext, to string, seq int, branch, auth, ct, body string) {
	p.t.Helper()
	contact := "sips:shared-phone@example.invalid:5061"
	if p.sipTLS {
		contact = "sip:shared-phone@example.invalid:5061;transport=tls"
	}
	p.send(fmt.Sprintf("%s %s SIP/2.0\r\nVia: SIP/2.0/TLS %s;branch=z9hG4bK-%s-%d;rport\r\nFrom: <sip:%s@127.0.0.1>;tag=inbound-phone\r\nTo: %s\r\nCall-ID: handset-call\r\nCSeq: %d %s\r\nContact: <%s>\r\n%s%sContent-Length: %d\r\n\r\n%s", method, target, p.conn.LocalAddr(), branch, seq, ext, to, seq, method, contact, auth, ct, len(body), body))
}

func (p *sharedHandset) inviteChallenge(seq int) string {
	p.t.Helper()
	p.request("INVITE", "1002", "", "", seq)
	response := p.read()
	checkResponse(p.t, response, 401)
	return response
}

func TestHandsetInviteAuthAndDialog(t *testing.T) {
	cfg, client := sharedConfig(t)
	accepted := make(chan string, 4)
	answered := make(chan struct{})
	ended := make(chan struct{}, 1)
	cfg.OnInvite = func(ctx context.Context, invite IncomingInvite) {
		if invite.Current == nil || !invite.Current() {
			t.Error("active registration not available to handler")
		}
		accepted <- invite.Extension + " " + invite.Number + " " + invite.Peer.String() + " " + string(invite.SDP)
		invite.Ringing()
		done, hangup, err := invite.Answer([]byte("answer"))
		if err != nil {
			t.Errorf("accept: %v", err)
			return
		}
		defer hangup()
		close(answered)
		<-done
		<-ctx.Done()
		ended <- struct{}{}
	}
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := sharedPhone(t, e, client)
	p.bind("1001", testPassword, false)
	// The connection alone is not sufficient to place a call for another account.
	p.request("INVITE", "1002", "", "", 1)
	checkResponse(t, p.read(), 403)
	p.bind("1002", secondPass, false)
	other := sharedPhone(t, e, client)
	other.request("INVITE", "1002", "", "", 2)
	checkResponse(t, other.read(), 403)
	ch := p.inviteChallenge(3)
	p.request("INVITE", "1002", "", authFor(t, ch, "1001", testPassword, "INVITE", dialURI), 4)
	checkResponse(t, p.read(), 401)
	p.request("INVITE", "1002", "", authFor(t, ch, "1002", testPassword, "INVITE", dialURI), 5)
	checkResponse(t, p.read(), 401)
	auth := authFor(t, ch, "1002", secondPass, "INVITE", dialURI)
	p.request("INVITE", "1002", "<sip:5550123@127.0.0.1>", auth, 6)
	checkResponse(t, p.read(), 400)
	if len(accepted) != 0 {
		t.Fatal("invalid INVITE reached callback")
	}
	p.request("INVITE", "1002", "", auth, 7)
	checkResponse(t, p.read(), 100)
	ring := p.read()
	checkResponse(t, ring, 180)
	response := p.read()
	checkResponse(t, response, 200)
	if header(ring, "To") != header(response, "To") {
		t.Fatal("dialog tag changed on answer")
	}
	if !strings.HasSuffix(response, "\r\n\r\nanswer") || !strings.Contains(header(response, "Contact"), "sips:1002@") {
		t.Fatal("invalid answer")
	}
	if got := <-accepted; got != "1002 5550100 127.0.0.1 offer" {
		t.Fatalf("incorrect routing %s", got)
	}
	to := header(response, "To")
	p.request("ACK", "1002", to, "", 7)
	select {
	case <-answered:
	case <-time.After(time.Second):
		t.Fatal("ACK did not complete call setup")
	}
	p.request("INVITE", "1002", "", auth, 8)
	checkResponse(t, p.read(), 401)
	other.request("BYE", "1002", to, "", 9)
	checkResponse(t, other.read(), 481)
	p.request("BYE", "1001", to, "", 10)
	checkResponse(t, p.read(), 481)
	p.request("BYE", "1002", to, "", 11)
	checkResponse(t, p.read(), 200)
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("valid BYE did not terminate media")
	}
}

func TestHandsetCancelBeforeAnswer(t *testing.T) {
	cfg, client := sharedConfig(t)
	cancelled := make(chan struct{})
	cfg.OnInvite = func(ctx context.Context, invite IncomingInvite) {
		<-ctx.Done()
		close(cancelled)
	}
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := sharedPhone(t, e, client)
	p.bind("1002", secondPass, false)
	ch := p.inviteChallenge(1)
	p.request("INVITE", "1002", "", authFor(t, ch, "1002", secondPass, "INVITE", dialURI), 2)
	checkResponse(t, p.read(), 100)
	p.request("CANCEL", "1002", "", "", 2)
	checkResponse(t, p.read(), 200)
	checkResponse(t, p.read(), 487)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("CANCEL did not stop call setup")
	}
}

func TestHandsetLocalHangup(t *testing.T) {
	cfg, client := sharedConfig(t)
	ended := make(chan struct{})
	cfg.OnInvite = func(ctx context.Context, invite IncomingInvite) {
		done, hangup, err := invite.Answer([]byte("answer"))
		if err != nil {
			t.Errorf("answer failed: %v", err)
			return
		}
		hangup()
		<-done
		<-ctx.Done()
		close(ended)
	}
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := sharedPhone(t, e, client)
	p.bind("1002", secondPass, false)
	ch := p.inviteChallenge(1)
	p.request("INVITE", "1002", "", authFor(t, ch, "1002", secondPass, "INVITE", dialURI), 2)
	checkResponse(t, p.read(), 100)
	answer := p.read()
	checkResponse(t, answer, 200)
	p.request("ACK", "1002", header(answer, "To"), "", 2)
	bye := p.read()
	if !strings.HasPrefix(bye, "BYE sips:shared-phone@"+p.conn.LocalAddr().String()+" ") ||
		header(bye, "From") != header(answer, "To") || header(bye, "To") != header(answer, "From") ||
		header(bye, "Call-ID") != header(answer, "Call-ID") {
		t.Fatal("BYE not routed to the originating handset dialog")
	}
	p.send(fmt.Sprintf("SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: %s\r\nContent-Length: 0\r\n\r\n", header(bye, "Via"), header(bye, "From"), header(bye, "To"), header(bye, "Call-ID"), header(bye, "CSeq")))
	select {
	case <-ended:
	case <-time.After(time.Second):
		t.Fatal("local hangup did not close SIP dialog")
	}
}

func TestHandsetUnregisterDuringSetup(t *testing.T) {
	cfg, client := sharedConfig(t)
	cancelled := make(chan struct{})
	cfg.OnInvite = func(ctx context.Context, invite IncomingInvite) {
		<-ctx.Done()
		if invite.Current == nil || invite.Current() {
			t.Error("stale registration reported as valid")
		}
		close(cancelled)
	}
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := sharedPhone(t, e, client)
	p.bind("1002", secondPass, false)
	ch := p.inviteChallenge(1)
	p.request("INVITE", "1002", "", authFor(t, ch, "1002", secondPass, "INVITE", dialURI), 2)
	checkResponse(t, p.read(), 100)
	p.bind("1002", secondPass, true)
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("unregister did not cancel call setup")
	}
	checkResponse(t, p.read(), 480)
}

// Exercise the two real signaling and media transports together. The echo
// endpoint takes the place of a cellular call so no modem is accessed.
func TestHandsetMutualTLSAndSRTP(t *testing.T) {
	cfg, client := sharedConfig(t)
	local := netip.MustParseAddr("127.0.0.1")
	phone, err := media.OpenSecure(local, local)
	if err != nil {
		t.Fatal(err)
	}
	defer phone.Close()
	ended := make(chan struct{})
	cfg.OnInvite = func(ctx context.Context, invite IncomingInvite) {
		defer close(ended)
		bridge, err := media.OpenSecure(local, invite.Peer)
		if err != nil {
			t.Error(err)
			return
		}
		defer bridge.Close()
		invite.Ringing()
		answer, err := bridge.Answer(invite.SDP)
		if err != nil {
			t.Error(err)
			return
		}
		done, hangup, err := invite.Answer(answer)
		if err != nil {
			t.Error(err)
			return
		}
		defer hangup()
		frame, err := bridge.ReadPCM(ctx)
		if err != nil || len(frame) != 160 || frame[0] != 1008 {
			t.Error("did not receive authenticated audio at the bridge")
			return
		}
		if err := bridge.WritePCM(frame); err != nil {
			t.Error(err)
			return
		}
		<-done
	}
	e, err := Start(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	p := sharedPhone(t, e, client)
	p.sipTLS = true
	offer := strings.Replace(string(phone.Offer()), "RTP/SAVP", "RTP/AVP", 1)
	p.bind("1001", testPassword, false)
	p.bind("1002", secondPass, false)
	p.requestSDP("INVITE", "1002", "", "", 1, offer)
	challenge := p.read()
	checkResponse(t, challenge, 401)
	auth := authFor(t, challenge, "1002", secondPass, "INVITE", dialURI)
	p.requestSDP("INVITE", "1002", "", auth, 2, offer)
	checkResponse(t, p.read(), 100)
	ring := p.read()
	checkResponse(t, ring, 180)
	response := p.read()
	checkResponse(t, response, 200)
	_, answer, _ := strings.Cut(response, "\r\n\r\n")
	// A baresip handset routes ACK and BYE to the advertised Contact.
	target := strings.Trim(header(response, "Contact"), "<>")
	if target != fmt.Sprintf("sip:1002@%s:%d;transport=tls", e.hostname, e.address.Port()) ||
		header(ring, "Contact") != header(response, "Contact") || !strings.Contains(answer, " RTP/AVP 8") {
		t.Fatal("handset cannot route its ACK to this Contact or did not negotiate SDES")
	}
	// This synthetic media peer originally generated a SAVP offer.
	if err := phone.Accept([]byte(strings.Replace(answer, "RTP/AVP", "RTP/SAVP", 1))); err != nil {
		t.Fatal(err)
	}
	to := header(response, "To")
	p.sendRequest("ACK", target, "1002", to, 2, "ACK", "", "", "")
	frame := make([]int16, 160)
	for i := range frame {
		frame[i] = 1000
	}
	if err := phone.WritePCM(frame); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if received, err := phone.ReadPCM(ctx); err != nil || len(received) != 160 || received[0] != 1008 {
		t.Fatal("handset did not receive the returned SRTP audio")
	}
	p.sendRequest("BYE", target, "1002", to, 3, "BYE", "", "", "")
	checkResponse(t, p.read(), 200)
	select {
	case <-ended:
	case <-ctx.Done():
		t.Fatal("handset BYE did not stop the echo endpoint")
	}
}

func TestDialogContactTransportPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, transport, scheme, contact, route, want string
	}{
		{"direct TLS", "TLS", "sip", "sip", "", "sip:1002@sip.example.net:64000;transport=tls"},
		{"SIPS target", "TLS", "sips", "sip", "", "sips:1002@sip.example.net:64000"},
		{"SIPS contact", "TLS", "sip", "sips", "", "sips:1002@sip.example.net:64000"},
		{"SIPS route", "TLS", "sip", "sip", "sips", "sips:1002@sip.example.net:64000"},
		{"LAN UDP", "UDP", "sip", "sip", "", "sip:1002@sip.example.net:64000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := Endpoint{transport: tc.transport, hostname: "sip.example.net", address: netip.MustParseAddrPort("127.0.0.1:64000")}
			req := sip.NewRequest(sip.INVITE, sip.Uri{Scheme: tc.scheme, Host: "example.invalid"})
			req.AppendHeader(&sip.ContactHeader{Address: sip.Uri{Scheme: tc.contact, Host: "untrusted.invalid", Port: 5060}})
			if tc.route != "" {
				req.AppendHeader(&sip.RecordRouteHeader{Address: sip.Uri{Scheme: tc.route, Host: "untrusted.invalid"}})
			}
			contact := e.dialogContact("1002", e.sipOverTLS(req))
			if contact.Address.String() != tc.want {
				t.Fatal("incorrect dialog contact")
			}
		})
	}
}
