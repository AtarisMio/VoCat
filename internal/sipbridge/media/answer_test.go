package media

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestAnswerSelectsOnlyOfferedG711(t *testing.T) {
	session, peer, destination := openSession(t)
	port := peer.LocalAddr().(*net.UDPAddr).Port
	offer := answer(port, loopback.String(), "111 0 8", "a=rtpmap:111 opus/48000/2\r\na=rtpmap:0 PCMU/8000/1\r\na=sendrecv\r\n")
	sdp, err := session.Answer(offer)
	if err != nil {
		t.Fatal(err)
	}
	audio := fmt.Sprintf("m=audio %d RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n", destination.Port())
	if !strings.Contains(string(sdp), audio) || strings.Count(string(sdp), "a=rtpmap:") != 1 || !strings.Contains(string(sdp), "a=sendrecv\r\n") || strings.Contains(string(sdp), "crypto:") {
		t.Fatal("SDP answer did not select only PCMU at the local port")
	}
	if again, err := session.Answer(offer); err != nil || !bytes.Equal(again, sdp) {
		t.Fatal("repeated offer changed negotiated SDP")
	}
	if _, err := session.Answer(answer(port, loopback.String(), "8", "")); err == nil {
		t.Fatal("accepted a change to an active session")
	}

	for _, payload := range []byte{8, 0} {
		packet := []byte{0x80, payload, 0, 1, 0, 0, 0, 0, 0, 0, 0, 7, 0xce}
		if _, err := peer.WriteToUDPAddrPort(packet, destination); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if got, err := session.ReadPCM(ctx); err != nil || len(got) != 1 || got[0] != 988 {
		t.Fatal("accepted an unselected codec or discarded the negotiated one")
	}
}

func TestAnswerRejectsUnusableOffers(t *testing.T) {
	session, peer, _ := openSession(t)
	port := peer.LocalAddr().(*net.UDPAddr).Port
	for name, offer := range map[string][]byte{
		"foreign peer":   answer(port, "127.0.0.2", "8", ""),
		"disabled":       answer(0, loopback.String(), "8", ""),
		"hold":           answer(port, loopback.String(), "8", "a=sendonly\r\n"),
		"unsupported":    answer(port, loopback.String(), "101", "a=rtpmap:101 telephone-event/8000\r\n"),
		"wrong clock":    answer(port, loopback.String(), "8", "a=rtpmap:8 PCMA/16000\r\n"),
		"second audio":   answer(port, loopback.String(), "8", "m=audio 1234 RTP/AVP 0\r\n"),
		"video":          answer(port, loopback.String(), "8", "m=video 5000 RTP/AVP 96\r\n"),
		"mixed security": answer(port, loopback.String(), "8", "a=crypto:1 "+sdesSuite+" inline:invalid\r\n"),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := session.Answer(offer); err == nil || got != nil {
				t.Fatal("accepted an incompatible offer")
			}
		})
	}
}

func secureLoopback(t *testing.T) *Session {
	t.Helper()
	s, err := OpenSecure(loopback, loopback)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestSecureAnswerSelectsSDESAndTransfersBothDirections(t *testing.T) {
	phone, bridge := secureLoopback(t), secureLoopback(t)
	offer := strings.Replace(string(phone.Offer()), "a=crypto:1 ", "a=crypto:3 AES_CM_128_HMAC_SHA1_32 inline:"+strings.Repeat("B", 40)+"\r\na=crypto:7 ", 1)
	reply, err := bridge.Answer([]byte(offer))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(reply, []byte("a=crypto:")) != 1 || !bytes.Contains(reply, []byte("a=crypto:7 "+sdesSuite+" inline:")) ||
		!bytes.Contains(reply, []byte(" RTP/SAVP 8\r\n")) || bytes.Count(reply, []byte("a=rtpmap:")) != 1 {
		t.Fatal("did not select the supported proposal tag and a single G.711 codec")
	}
	// The original phone Session advertised tag 1. Adapt only the tag back
	// for its strict answer validation, leaving the negotiated keys intact.
	if err := phone.Accept(bytes.Replace(reply, []byte("a=crypto:7 "), []byte("a=crypto:1 "), 1)); err != nil {
		t.Fatal(err)
	}
	frame := make([]int16, packetSamples)
	for i := range frame {
		frame[i] = 1000
	}
	for _, pair := range [][2]*Session{{phone, bridge}, {bridge, phone}} {
		from, to := pair[0], pair[1]
		if err := from.WritePCM(frame); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		got, err := to.ReadPCM(ctx)
		cancel()
		if err != nil || len(got) != len(frame) || got[0] != 1008 {
			t.Fatal("authenticated audio did not reach the other endpoint")
		}
	}
}

func TestSecureAnswerRejectsDowngrade(t *testing.T) {
	phone, bridge := secureLoopback(t), secureLoopback(t)
	offer := string(phone.Offer())
	before, crypto, _ := strings.Cut(offer, "a=crypto:")
	for name, sdp := range map[string]string{
		"plain":                  strings.Replace(before, "RTP/SAVP", "RTP/AVP", 1),
		"missing key":            before,
		"unsupported suite":      strings.Replace(offer, sdesSuite, "AES_CM_128_HMAC_SHA1_32", 1),
		"malformed key":          before + "a=crypto:1 " + sdesSuite + " inline:broken\r\n",
		"duplicate tag":          offer + "a=crypto:" + crypto,
		"invalid tag":            strings.Replace(offer, "a=crypto:1 ", "a=crypto:-1 ", 1),
		"unsupported parameters": strings.TrimSpace(offer) + " UNENCRYPTED_SRTP\r\n",
		"reflected local key":    string(bridge.Offer()),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := bridge.Answer([]byte(sdp)); err == nil || got != nil {
				t.Fatal("accepted an invalid SRTP offer")
			}
		})
	}
}
