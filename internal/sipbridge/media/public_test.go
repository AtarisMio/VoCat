package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pion/srtp/v3"
)

// No test sends to this example address. Substitute loopback at the
// handset to model the router's port mapping.
var advertisedIP = netip.MustParseAddr("8.8.8.8")

func freePublicMediaPort(t *testing.T) netip.AddrPort {
	t.Helper()
	temporary := listenUDP(t)
	addr := temporary.LocalAddr().(*net.UDPAddr).AddrPort()
	if err := temporary.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func publicSession(t *testing.T, peer netip.Addr) (*Session, netip.AddrPort) {
	t.Helper()
	addr := freePublicMediaPort(t)
	session, err := OpenPublicSecure(loopback, peer, advertisedIP, addr.Port())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if session.conn.LocalAddr().(*net.UDPAddr).AddrPort() != addr {
		t.Fatal("did not bind exact mapped socket")
	}
	return session, addr
}

func TestPublicMediaRequiresSecureExplicitMapping(t *testing.T) {
	taken := listenUDP(t)
	port := freePublicMediaPort(t).Port()
	private := netip.MustParseAddr("192.168.5.5")
	for _, tc := range []struct {
		peer, external netip.Addr
		port           uint16
	}{
		{loopback, advertisedIP, 0},
		{loopback, advertisedIP, taken.LocalAddr().(*net.UDPAddr).AddrPort().Port()},
		{loopback, netip.IPv4Unspecified(), port},
		{loopback, netip.IPv6Loopback(), port},
		{loopback, loopback, port},
		{loopback, private, port},
		{loopback, netip.MustParseAddr("100.64.1.2"), port},
		{loopback, netip.MustParseAddr("203.0.113.18"), port},
		{private, advertisedIP, port},
	} {
		if s, err := OpenPublicSecure(loopback, tc.peer, tc.external, tc.port); err == nil {
			_ = s.Close()
			t.Fatal("accepted invalid or occupied mapping")
		}
	}

	session, _ := publicSession(t, loopback)
	phone := secureLoopback(t)
	for _, ip := range []string{"0.0.0.0", "::1", "127.0.0.2", "224.0.0.2", "169.254.1.1", "192.0.2.11"} {
		offer := bytes.ReplaceAll(phone.Offer(), []byte(loopback.String()), []byte(ip))
		if _, err := session.Answer(offer); err == nil {
			t.Fatalf("accepted unexpected SDP address %s", ip)
		}
	}
	if err := session.Accept(answer(4000, "192.168.1.2", "8", "")); err == nil {
		t.Fatal("accepted plaintext")
	}
	if err := phone.Accept(bytes.ReplaceAll(session.Offer(), []byte(advertisedIP.String()), []byte("192.168.1.2"))); err == nil {
		t.Fatal("LAN media unexpectedly relaxed the peer restriction")
	}
}

func TestPublicSecureNATRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		ip           string
		handsetDials bool
	}{
		{"10.23.14.10", true},
		{"100.86.3.2", false},
		{"127.0.0.1", true},
	} {
		t.Run(tc.ip, func(t *testing.T) {
			bridge, endpoint := publicSession(t, loopback)
			phone := secureLoopback(t)
			// The port in the SDP is deliberately unrelated to the sender.
			trap := listenUDP(t)
			trapPort := trap.LocalAddr().(*net.UDPAddr).Port
			rewritePhone := func(sdp []byte) []byte {
				oldPort := phone.conn.LocalAddr().(*net.UDPAddr).Port
				s := strings.ReplaceAll(string(sdp), loopback.String(), tc.ip)
				return []byte(strings.Replace(s, fmt.Sprintf("m=audio %d ", oldPort), fmt.Sprintf("m=audio %d ", trapPort), 1))
			}
			forward := func(sdp []byte) []byte {
				if bytes.Count(sdp, []byte(advertisedIP.String())) != 2 || bytes.Contains(sdp, []byte(loopback.String())) || !bytes.Contains(sdp, []byte(fmt.Sprintf("m=audio %d RTP/SAVP ", endpoint.Port()))) {
					t.Fatal("invalid SDP mapping or encryption profile")
				}
				return bytes.ReplaceAll(sdp, []byte(advertisedIP.String()), []byte(loopback.String()))
			}
			if tc.handsetDials {
				reply, err := bridge.Answer(rewritePhone(phone.Offer()))
				if err != nil {
					t.Fatal(err)
				}
				if err = phone.Accept(forward(reply)); err != nil {
					t.Fatal(err)
				}
			} else {
				reply, err := phone.Answer(forward(bridge.Offer()))
				if err != nil {
					t.Fatal(err)
				}
				if err = bridge.Accept(rewritePhone(reply)); err != nil {
					t.Fatal(err)
				}
			}
			frame := make([]int16, packetSamples)
			if err := bridge.WritePCM(frame); err != nil {
				t.Fatal(err)
			}
			if err := trap.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); err != nil {
				t.Fatal(err)
			}
			if _, _, err := trap.ReadFromUDP(make([]byte, 256)); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal("unexpected traffic to unverified SDP address", err)
			}
			for i := range frame {
				frame[i] = 1000
			}
			for _, pair := range [][2]*Session{{phone, bridge}, {bridge, phone}} {
				if err := pair[0].WritePCM(frame); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				pcm, err := pair[1].ReadPCM(ctx)
				cancel()
				if err != nil || len(pcm) != packetSamples || pcm[0] != 1008 {
					t.Fatal("SRTP audio missing or stale audio was buffered before port validation", err)
				}
			}
		})
	}
}

func TestPublicMediaPinsAuthenticatedSource(t *testing.T) {
	bridge, dest := publicSession(t, loopback)
	phone := secureLoopback(t)
	offer := bytes.ReplaceAll(phone.Offer(), []byte(loopback.String()), []byte("10.1.2.3"))
	if _, err := bridge.Answer(offer); err != nil {
		t.Fatal(err)
	}
	key := phone.localKey
	enc, err := srtp.CreateContext(key[:16], key[16:], srtp.ProtectionProfileAes128CmHmacSha1_80)
	if err != nil {
		t.Fatal(err)
	}
	encrypt := func(seq uint16, pt byte) []byte {
		wire := []byte{0x80, pt, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0xfa}
		binary.BigEndian.PutUint16(wire[2:4], seq)
		out, err := enc.EncryptRTP(nil, wire, nil)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	send := func(src *net.UDPConn, destination netip.AddrPort, packet []byte) {
		if _, err := src.WriteToUDPAddrPort(packet, destination); err != nil {
			t.Fatal(err)
		}
	}
	none := func(s *Session) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		if _, err := s.ReadPCM(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("accepted untrusted, replayed or unsupported media", err)
		}
	}
	other, actual := listenUDP(t), listenUDP(t)
	// This packet authenticates, but it consists entirely of padding.
	padding, err := enc.EncryptRTP(nil, []byte{0xa0, payloadALaw, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	wrongType := encrypt(1, payloadMuLaw)
	good := encrypt(2, payloadALaw)
	tampered := bytes.Clone(good)
	tampered[len(tampered)-1] ^= 0xff
	for _, bad := range [][]byte{{0x80}, good[:rtpHeaderSize+1], padding, wrongType, tampered} {
		send(other, dest, bad)
	}
	none(bridge)
	if phone.PublicMediaReady() != nil || bridge.PublicMediaReady() == nil {
		t.Fatal("only public media must wait for authentication")
	}
	select {
	case <-bridge.PublicMediaReady():
		t.Fatal("invalid packets triggered readiness")
	default:
	}
	send(actual, dest, good)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	pcm, err := bridge.ReadPCM(ctx)
	if err != nil || len(pcm) != 1 || pcm[0] != 1008 {
		t.Fatal("failed to learn the first authenticated media port", err)
	}
	select {
	case <-bridge.PublicMediaReady():
	default:
		t.Fatal("authenticated G.711 did not signal readiness")
	}
	send(actual, dest, good)
	send(other, dest, encrypt(3, payloadALaw))
	none(bridge)
	if err = bridge.WritePCM(make([]int16, packetSamples)); err != nil {
		t.Fatal(err)
	}
	if err = actual.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	_ = readFrame(t, actual)

	// An authenticated packet from the wrong IP must never claim the port.
	foreign, foreignDest := publicSession(t, netip.MustParseAddr("1.1.1.1"))
	if _, err = foreign.Answer(offer); err != nil {
		t.Fatal(err)
	}
	send(actual, foreignDest, good)
	none(foreign)
}
