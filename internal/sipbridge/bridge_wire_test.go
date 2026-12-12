package sipbridge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/icholy/digest"

	"vocat/internal/sipbridge/endpoint"
)

func TestIncomingCallAcrossSIPAndRTP(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	reservation := listenWireUDP(t)
	address := reservation.LocalAddr().(*net.UDPAddr).AddrPort()
	if err := reservation.Close(); err != nil {
		t.Fatal(err)
	}
	const password = "test-sip-wire-credential"
	carrierPCM := newTestPCM()
	carrier := &testIMS{state: "ringing", media: carrierPCM}
	options := Options{
		DeviceID: "ec20",
		Endpoint: endpoint.Config{
			Listen: address, Allowed: netip.MustParsePrefix("127.0.0.1/32"),
			Extension: "1001", Password: password,
		},
	}
	bridge, err := Start(ctx, options, carrier, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}

	phone, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(address))
	if err != nil {
		t.Fatal(err)
	}
	defer phone.Close()
	if err := phone.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	phoneAddress := phone.LocalAddr().String()
	uri := "sip:" + address.String()
	registration := func(cseq int, auth string) string {
		t.Helper()
		writeWireSIP(t, phone, "REGISTER %s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK-wire-register%d;rport\r\nFrom: <sip:1001@127.0.0.1>;tag=wire-register\r\nTo: <sip:1001@127.0.0.1>\r\nCall-ID: register-wire-test\r\nCSeq: %d REGISTER\r\nContact: <sip:wire-contact@%s>\r\nExpires: 60\r\n%sContent-Length: 0\r\n\r\n",
			uri, phoneAddress, cseq, cseq, phoneAddress, auth)
		return string(readWireUDP(t, phone))
	}
	challengePacket := registration(1, "")
	requireWirePrefix(t, challengePacket, "SIP/2.0 401 ")
	challenge, err := digest.ParseChallenge(wireHeader(challengePacket, "WWW-Authenticate"))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := digest.Digest(challenge, digest.Options{
		Method: "REGISTER", URI: uri, Username: "1001", Password: password, Count: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	requireWirePrefix(t, registration(2, "Authorization: "+auth.String()+"\r\n"), "SIP/2.0 200 ")

	rtpPhone := listenWireUDP(t)
	if err := rtpPhone.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	bridge.Incoming("ec20", "incoming-1", "+4312345")
	invite := string(readWireUDP(t, phone))
	requireWirePrefix(t, invite, "INVITE sip:wire-contact@")
	if from := wireHeader(invite, "From"); !strings.Contains(from, "<sip:+4312345@") {
		t.Fatalf("carrier caller ID is missing from INVITE: %s", from)
	}
	if got := bridge.call(bridge.deviceID, "incoming-1").State; got != "ringing" {
		t.Fatalf("carrier was answered before handset response, state=%s", got)
	}
	_, offer, _ := strings.Cut(invite, "\r\n\r\n")
	var offeredPort uint16
	for line := range strings.SplitSeq(offer, "\r\n") {
		if _, err := fmt.Sscanf(line, "m=audio %d RTP/AVP 8 0", &offeredPort); err == nil {
			break
		}
	}
	if offeredPort == 0 {
		t.Fatalf("missing G.711 media address in offer: %q", offer)
	}

	rtpPort := rtpPhone.LocalAddr().(*net.UDPAddr).Port
	answer := fmt.Sprintf("v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nc=IN IP4 127.0.0.1\r\nt=0 0\r\nm=audio %d RTP/AVP 8\r\na=rtpmap:8 PCMA/8000\r\na=sendrecv\r\n", rtpPort)
	to := wireHeader(invite, "To") + ";tag=wire-handset"
	writeWireSIP(t, phone, "SIP/2.0 200 OK\r\nVia: %s\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: %s\r\nContact: <sip:wire-contact@%s>\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
		wireHeader(invite, "Via"), wireHeader(invite, "From"), to, wireHeader(invite, "Call-ID"),
		wireHeader(invite, "CSeq"), phoneAddress, len(answer), answer)
	ack := string(readWireUDP(t, phone))
	requireWirePrefix(t, ack, "ACK sip:wire-contact@")
	if wireHeader(ack, "Call-ID") != wireHeader(invite, "Call-ID") {
		t.Fatal("ACK has a different Call-ID")
	}

	carrierSamples := make([]int16, 160)
	for i := range carrierSamples {
		carrierSamples[i] = 1000
	}
	carrierPCM.incoming <- carrierSamples
	var rtpPacket [1600]byte
	n, rtpBridge, err := rtpPhone.ReadFromUDPAddrPort(rtpPacket[:])
	if err != nil {
		t.Fatal(err)
	}
	expectedSource := netip.AddrPortFrom(address.Addr(), offeredPort)
	if rtpBridge != expectedSource {
		t.Fatalf("RTP sourced from %s, want %s", rtpBridge, expectedSource)
	}
	if n != 172 || rtpPacket[0] != 0x80 || rtpPacket[1]&0x7f != 8 ||
		!bytes.Equal(rtpPacket[12:n], bytes.Repeat([]byte{0xfa}, 160)) {
		t.Fatalf("carrier PCM did not reach handset as PCMA RTP: %x", rtpPacket[:n])
	}

	phonePacket := append([]byte{0x80, 8, 0, 1, 0, 0, 0, 0, 0, 0, 0, 7}, bytes.Repeat([]byte{0x7a}, 160)...)
	if _, err := rtpPhone.WriteToUDPAddrPort(phonePacket, rtpBridge); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-carrierPCM.written:
		if len(got) != 160 {
			t.Fatalf("carrier received %d PCM samples, want 160", len(got))
		}
		for i, sample := range got {
			if sample != -1008 {
				t.Fatalf("carrier PCM sample %d = %d, want -1008", i, sample)
			}
		}
	case <-ctx.Done():
		t.Fatal("handset RTP did not reach the carrier")
	}

	writeWireSIP(t, phone, "BYE sip:1001@%s SIP/2.0\r\nVia: SIP/2.0/UDP %s;branch=z9hG4bK-wire-bye;rport\r\nFrom: %s\r\nTo: %s\r\nCall-ID: %s\r\nCSeq: 2 BYE\r\nContent-Length: 0\r\n\r\n",
		address, phoneAddress, to, wireHeader(invite, "From"), wireHeader(invite, "Call-ID"))
	requireWirePrefix(t, string(readWireUDP(t, phone)), "SIP/2.0 200 ")
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for bridge.call(bridge.deviceID, "incoming-1").State != "ended" {
		select {
		case <-ctx.Done():
			t.Fatal("handset BYE did not hang up the carrier call")
		case <-ticker.C:
		}
	}
	carrier.mu.Lock()
	defer carrier.mu.Unlock()
	if carrier.answered != 1 || carrier.hungUp != 1 {
		t.Fatalf("carrier answer=%d, hangup=%d, want one of each", carrier.answered, carrier.hungUp)
	}
}

func listenWireUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	address := netip.MustParseAddrPort("127.0.0.1:0")
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(address))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func writeWireSIP(t *testing.T, conn *net.UDPConn, format string, args ...any) {
	t.Helper()
	if _, err := conn.Write(fmt.Appendf(nil, format, args...)); err != nil {
		t.Fatal(err)
	}
}

func readWireUDP(t *testing.T, conn *net.UDPConn) []byte {
	t.Helper()
	var packet [2048]byte
	n, err := conn.Read(packet[:])
	if err != nil {
		t.Fatal(err)
	}
	return packet[:n]
}

func wireHeader(packet, name string) string {
	for line := range strings.SplitSeq(packet, "\r\n") {
		header, value, found := strings.Cut(line, ":")
		if found && strings.EqualFold(header, name) {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func requireWirePrefix(t *testing.T, packet, prefix string) {
	t.Helper()
	if !strings.HasPrefix(packet, prefix) {
		t.Fatalf("expected SIP packet beginning %q, got %q", prefix, packet)
	}
}
