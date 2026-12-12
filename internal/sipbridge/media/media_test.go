package media

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pion/srtp/v3"
)

var loopback = netip.MustParseAddr("127.0.0.1")

func TestSecureSessionAuthenticatesBothMediaDirections(t *testing.T) {
	session, err := OpenSecure(loopback, loopback)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	peer := listenUDP(t)
	port := peer.LocalAddr().(*net.UDPAddr).Port
	if !bytes.Contains(session.Offer(), []byte(" RTP/SAVP 8 0\r\n")) ||
		!bytes.Contains(session.Offer(), []byte("a=crypto:1 "+sdesSuite+" inline:")) {
		t.Fatal("secure offer did not require SDES-SRTP")
	}
	plain := answer(port, "127.0.0.1", "8", "")
	if err = session.Accept(plain); err == nil {
		t.Fatal("secure session accepted a plaintext RTP answer")
	}
	var inboundKey sdesKey
	copy(inboundKey[:], bytes.Repeat([]byte{0x28}, len(inboundKey)))
	secure := bytes.Replace(plain, []byte("RTP/AVP"), []byte("RTP/SAVP"), 1)
	secure = fmt.Appendf(secure, "a=crypto:1 %s inline:%s\r\n", sdesSuite, base64.StdEncoding.EncodeToString(inboundKey[:]))
	if err = session.Accept(secure); err != nil {
		t.Fatal(err)
	}

	samples := make([]int16, packetSamples)
	for i := range samples {
		samples[i] = 1000
	}
	if err = session.WritePCM(samples); err != nil {
		t.Fatal(err)
	}
	if err = peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	wire := readFrame(t, peer)
	const profile = srtp.ProtectionProfileAes128CmHmacSha1_80
	const authenticationTagSize = 10
	if len(wire) != rtpHeaderSize+packetSamples+authenticationTagSize || bytes.Contains(wire, bytes.Repeat([]byte{0xfa}, packetSamples)) {
		t.Fatal("outbound G.711 payload was not encrypted and authenticated")
	}
	decoder, err := srtp.CreateContext(session.localKey[:16], session.localKey[16:], profile)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.DecryptRTP(nil, wire, nil)
	if err != nil || !bytes.Equal(decoded[rtpHeaderSize:], bytes.Repeat([]byte{0xfa}, packetSamples)) {
		t.Fatal("peer did not recover the outbound G.711 samples")
	}

	encoder, err := srtp.CreateContext(inboundKey[:16], inboundKey[16:], profile)
	if err != nil {
		t.Fatal(err)
	}
	inbound := []byte{0x80, 8, 0, 1, 0, 0, 0, 0, 0, 0, 0, 7, 0xfa}
	protected, err := encoder.EncryptRTP(nil, inbound, nil)
	if err != nil {
		t.Fatal(err)
	}
	tampered := bytes.Clone(protected)
	tampered[len(tampered)-1] ^= 1
	destination := session.conn.LocalAddr().(*net.UDPAddr).AddrPort()
	for _, packet := range [][]byte{inbound, tampered, protected, protected} {
		if _, err = peer.WriteToUDPAddrPort(packet, destination); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if got, err := session.ReadPCM(ctx); err != nil || !slices.Equal(got, []int16{1008}) {
		t.Fatalf("inbound authenticated samples: %v, %v", got, err)
	}
	empty, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if _, err = session.ReadPCM(empty); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("accepted media without integrity or accepted replayed media")
	}
}

func TestSessionTransfersG711Frames(t *testing.T) {
	for _, codec := range []struct {
		name    string
		pt      byte
		wire    byte
		decoded int16
	}{
		{"PCMA", 8, 0xfa, 1008},
		{"PCMU", 0, 0xce, 988},
	} {
		t.Run(codec.name, func(t *testing.T) {
			session, peer, destination := openSession(t)
			if err := session.Accept(answer(peer.LocalAddr().(*net.UDPAddr).Port, "127.0.0.1", fmt.Sprint(codec.pt), "")); err != nil {
				t.Fatal(err)
			}

			frame := make([]int16, 320)
			for i := range frame {
				frame[i] = 1000
			}
			if err := session.WritePCM(frame[:80]); err != nil {
				t.Fatal(err)
			}
			if err := session.WritePCM(frame[80:]); err != nil {
				t.Fatal(err)
			}

			_ = peer.SetReadDeadline(time.Now().Add(time.Second))
			first := readFrame(t, peer)
			second := readFrame(t, peer)
			samples := bytes.Repeat([]byte{codec.wire}, 160)
			for _, packet := range [][]byte{first, second} {
				if len(packet) != 172 || packet[0] != 0x80 || packet[1]&0x7f != codec.pt || !bytes.Equal(packet[12:], samples) {
					t.Fatalf("unexpected RTP packet length/header/payload: %x", packet)
				}
			}
			if binary.BigEndian.Uint16(second[2:4])-binary.BigEndian.Uint16(first[2:4]) != 1 || binary.BigEndian.Uint32(second[4:8])-binary.BigEndian.Uint32(first[4:8]) != 160 || !bytes.Equal(first[8:12], second[8:12]) {
				t.Fatalf("sequence, timestamp, or SSRC changed unexpectedly: %x -> %x", first[:12], second[:12])
			}
			if _, err := peer.WriteToUDPAddrPort(second, destination); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			pcm, err := session.ReadPCM(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(pcm) != 160 {
				t.Fatalf("got %d samples, want 160", len(pcm))
			}
			for i, sample := range pcm {
				if sample != codec.decoded {
					t.Fatalf("sample[%d] = %d, want %d", i, sample, codec.decoded)
				}
			}
		})
	}
}

func TestSessionPinsRTPSourceAndParsesHeader(t *testing.T) {
	session, peer, destination := openSession(t)
	if err := session.Accept(answer(peer.LocalAddr().(*net.UDPAddr).Port, "127.0.0.1", "8", "")); err != nil {
		t.Fatal(err)
	}

	wrongPort := listenUDP(t)
	foreignPacket := append([]byte{0x80, 8, 0, 1, 0, 0, 0, 0, 0, 0, 0, 7}, 0xd5)
	if _, err := wrongPort.WriteToUDPAddrPort(foreignPacket, destination); err != nil {
		t.Fatal(err)
	}
	// One CSRC, a one-word extension, and three padding bytes.
	goodPacket := []byte{
		0xb1, 0x88, 0, 2, 0, 0, 0, 1, 0, 0, 0, 7,
		0, 0, 0, 9,
		0xbe, 0xde, 0, 1, 0, 0, 0, 0,
		0xfa, 0x7a, 0, 0, 3,
	}
	if _, err := peer.WriteToUDPAddrPort(goodPacket, destination); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	pcm, err := session.ReadPCM(ctx)
	if err != nil || !slices.Equal(pcm, []int16{1008, -1008}) {
		t.Fatalf("ReadPCM() = %v, %v", pcm, err)
	}
	short, stop := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer stop()
	if pcm, err := session.ReadPCM(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("packet from another UDP port reached ReadPCM(): %v, %v", pcm, err)
	}
}

func TestAcceptRejectsUnusableSDP(t *testing.T) {
	session, peer, _ := openSession(t)
	port := peer.LocalAddr().(*net.UDPAddr).Port
	tests := map[string][]byte{
		"wrong peer":    answer(port, "127.0.0.2", "8", ""),
		"wildcard":      answer(port, "0.0.0.0", "8", ""),
		"disabled":      answer(0, "127.0.0.1", "8", ""),
		"unsupported":   answer(port, "127.0.0.1", "101", "a=rtpmap:101 opus/48000/2\r\n"),
		"wrong clock":   answer(port, "127.0.0.1", "8", "a=rtpmap:8 PCMA/16000\r\n"),
		"tab mapping":   answer(port, "127.0.0.1", "8", "a=rtpmap:8\tPCMA/16000\r\n"),
		"wrong mapping": answer(port, "127.0.0.1", "0", "a=rtpmap:0 PCMA/8000\r\n"),
		"hold":          answer(port, "127.0.0.1", "8", "a=inactive\r\n"),
	}
	for name, sdp := range tests {
		t.Run(name, func(t *testing.T) {
			if err := session.Accept(sdp); err == nil {
				t.Fatalf("accepted unusable SDP: %q", sdp)
			}
		})
	}
	if err := session.Accept(answer(port, "127.0.0.1", "8", "a=sendrecv\r\na=rtpmap:8 PCMA/8000\r\n")); err != nil {
		t.Fatalf("valid answer following errors: %v", err)
	}
}

func TestOpenRejectsPeersOutsideTheLocalSubnet(t *testing.T) {
	if session, err := Open(loopback, netip.MustParseAddr("192.0.2.1")); err == nil {
		_ = session.Close()
		t.Fatal("Open accepted a peer outside the local subnet")
	}
}

func openSession(t *testing.T) (*Session, *net.UDPConn, netip.AddrPort) {
	t.Helper()
	session, err := Open(loopback, loopback)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	for line := range strings.SplitSeq(string(session.Offer()), "\r\n") {
		var port uint16
		if _, err := fmt.Sscanf(line, "m=audio %d RTP/AVP 8 0", &port); err == nil && port != 0 {
			return session, listenUDP(t), netip.AddrPortFrom(loopback, port)
		}
	}
	t.Fatalf("offer is missing the local audio port and G.711 codecs: %q", session.Offer())
	return nil, nil, netip.AddrPort{}
}

func listenUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(loopback, 0)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func readFrame(t *testing.T, peer *net.UDPConn) []byte {
	t.Helper()
	var buffer [1600]byte
	n, _, err := peer.ReadFromUDPAddrPort(buffer[:])
	if err != nil {
		t.Fatal(err)
	}
	return buffer[:n]
}

func answer(port int, ip, payloads, attributes string) []byte {
	return fmt.Appendf(nil, "v=0\r\no=- 1 1 IN IP4 %s\r\ns=-\r\nc=IN IP4 %s\r\nt=0 0\r\nm=audio %d RTP/AVP %s\r\n%s", ip, ip, port, payloads, attributes)
}
