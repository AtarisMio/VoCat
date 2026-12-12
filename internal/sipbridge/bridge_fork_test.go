package sipbridge

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/icholy/digest"

	"vocat/internal/sipbridge/endpoint"
)

func registerBranch(t *testing.T, addr netip.AddrPort, password string) *net.UDPConn {
	t.Helper()
	phone, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(addr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = phone.Close() })
	if err := phone.SetDeadline(time.Now().Add(4 * time.Second)); err != nil {
		t.Fatal(err)
	}
	uri := "sip:" + addr.String()
	register := func(seq int, auth string) string {
		t.Helper()
		local := phone.LocalAddr()
		writeWireSIP(t, phone, "REGISTER %s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK-%d-%d;rport\r\nFrom: <sip:1001@127.0.0.1>;tag=handset\r\nTo: <sip:1001@127.0.0.1>\r\nCall-ID: registration\r\nCSeq: %d REGISTER\r\nContact: <sip:phone@%s>\r\nExpires: 60\r\n%sContent-Length: 0\r\n\r\n", uri, local, local.(*net.UDPAddr).Port, seq, seq, local, auth)
		return string(readWireUDP(t, phone))
	}
	challenge, err := digest.ParseChallenge(wireHeader(register(1, ""), "WWW-Authenticate"))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := digest.Digest(challenge, digest.Options{Method: "REGISTER", URI: uri, Username: "1001", Password: password, Count: 1})
	if err != nil {
		t.Fatal(err)
	}
	requireWirePrefix(t, register(2, "Authorization: "+auth.String()+"\r\n"), "SIP/2.0 200 ")
	return phone
}

func branchReply(t *testing.T, phone *net.UDPConn, req, status, body string) {
	t.Helper()
	to := wireHeader(req, "To")
	if !strings.Contains(to, ";tag=") {
		to += ";tag=phone"
	}
	writeWireSIP(t, phone, "SIP/2.0 %s\r\nVia: %s\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: %s\r\nContact: <sip:phone@%s>\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s", status, wireHeader(req, "Via"), wireHeader(req, "From"), to, wireHeader(req, "Call-ID"), wireHeader(req, "CSeq"), phone.LocalAddr(), len(body), body)
}

func TestRingHandsets(t *testing.T) {
	for _, scenario := range []string{"late-answer", "simultaneous", "invalid-sdp", "decline", "all-decline", "carrier-cancel", "wakes-late"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			reservation := listenWireUDP(t)
			addr := reservation.LocalAddr().(*net.UDPAddr).AddrPort()
			_ = reservation.Close()
			pass := rand.Text()
			e, err := endpoint.Start(ctx, endpoint.Config{Listen: addr, Allowed: netip.MustParsePrefix("127.0.0.1/32"), Extension: "1001", Password: pass}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer e.Close()
			first := registerBranch(t, addr, pass)
			var second *net.UDPConn
			if scenario != "wakes-late" {
				second = registerBranch(t, addr, pass)
			}
			type outcome struct {
				leg phoneLeg
				err error
			}
			res := make(chan outcome, 1)
			ringCtx, stop := context.WithCancel(ctx)
			defer stop()
			go func() {
				leg, err := ringHandsets(ringCtx, e, "1001", mediaRoute{listen: addr}, "1234", scenario == "wakes-late")
				res <- outcome{leg, err}
			}()
			request := func(phone *net.UDPConn, method string) string {
				t.Helper()
				packet := string(readWireUDP(t, phone))
				requireWirePrefix(t, packet, method+" ")
				return packet
			}
			inviteA := request(first, "INVITE")
			branchReply(t, first, inviteA, "180 Ringing", "")
			if second == nil {
				second = registerBranch(t, addr, pass)
			}
			inviteB := request(second, "INVITE")
			branchReply(t, second, inviteB, "180 Ringing", "")
			if wireHeader(inviteA, "Call-ID") == wireHeader(inviteB, "Call-ID") {
				t.Fatal("legs reused a dialog")
			}
			// Each local media socket must be released even if a leg lost the race.
			defer func() {
				for _, invite := range []string{inviteA, inviteB} {
					_, line, _ := strings.Cut(invite, "m=audio ")
					var port int
					if _, err := fmt.Sscanf(line, "%d", &port); err != nil || port == 0 {
						t.Error("missing audio port")
						continue
					}
					sock, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
					if err != nil {
						t.Error("leaked media socket", err)
					} else {
						_ = sock.Close()
					}
				}
			}()
			rtp := listenWireUDP(t)
			answer := fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\na=sendrecv\r\n", rtp.LocalAddr().(*net.UDPAddr).Port)
			canceled := func(phone *net.UDPConn, invite string, late bool) {
				t.Helper()
				msg := request(phone, "CANCEL")
				if wireHeader(msg, "Call-ID") != wireHeader(invite, "Call-ID") {
					t.Fatal("wrong dialog canceled")
				}
				branchReply(t, phone, msg, "200 OK", "")
				if late {
					branchReply(t, phone, invite, "200 OK", answer)
					request(phone, "ACK")
					branchReply(t, phone, request(phone, "BYE"), "200 OK", "")
				} else {
					branchReply(t, phone, invite, "487 Request Terminated", "")
					request(phone, "ACK")
				}
			}
			switch scenario {
			case "simultaneous":
				branchReply(t, first, inviteA, "200 OK", answer)
			case "invalid-sdp":
				branchReply(t, first, inviteA, "200 OK", "invalid")
				request(first, "ACK")
				branchReply(t, first, request(first, "BYE"), "200 OK", "")
			case "carrier-cancel":
				stop()
				canceled(first, inviteA, false)
				canceled(second, inviteB, false)
				if got := <-res; got.leg != nil || !errors.Is(got.err, context.Canceled) {
					t.Fatal("carrier cancellation lost")
				}
				return
			case "decline", "all-decline":
				branchReply(t, first, inviteA, "486 Busy Here", "")
				request(first, "ACK")
				if scenario == "all-decline" {
					branchReply(t, second, inviteB, "603 Decline", "")
					request(second, "ACK")
					if got := <-res; got.leg != nil || !errors.Is(got.err, endpoint.ErrDeclined) {
						t.Fatal("declines did not end ringing")
					}
					return
				}
			}
			branchReply(t, second, inviteB, "200 OK", answer)
			if scenario == "simultaneous" {
				for _, phone := range []*net.UDPConn{first, second} {
					packet := string(readWireUDP(t, phone))
					if strings.HasPrefix(packet, "CANCEL ") {
						branchReply(t, phone, packet, "200 OK", "")
						packet = string(readWireUDP(t, phone))
					}
					requireWirePrefix(t, packet, "ACK ")
				}
			} else {
				request(second, "ACK")
			}
			got := <-res
			if got.err != nil || got.leg == nil {
				t.Fatal("no winning leg", got.err)
			}
			winner := second
			switch scenario {
			case "simultaneous":
				loser := first
				if strings.HasSuffix(inviteA, string(got.leg.(*sipPhone).Offer())) {
					winner, loser = first, second
				}
				branchReply(t, loser, request(loser, "BYE"), "200 OK", "")
			case "late-answer", "wakes-late":
				canceled(first, inviteA, scenario == "late-answer")
			}
			if channelClosed(got.leg.Done()) {
				t.Fatal("loser ended the winner's dialog")
			}
			closed := make(chan error, 1)
			go func() { closed <- got.leg.Close() }()
			branchReply(t, winner, request(winner, "BYE"), "200 OK", "")
			if err := <-closed; err != nil {
				t.Fatal(err)
			}
		})
	}
}
