package media

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// baresip "srtp" uses an AVP offer with SDES, while "srtp-mand" uses SAVP.
// Exercise the actual encrypted media path for a PCMU-first handset.
func TestHandsetAVPWithSDES(t *testing.T) {
	phone, bridge := secureLoopback(t), secureLoopback(t)
	offer := strings.Replace(string(phone.Offer()), "RTP/SAVP 8 0", "RTP/AVP 0 8 9 96 3 97 98 99 101", 1)
	offer = strings.Replace(offer, "PCMU/8000", "PCMU/8000/1", 1)
	offer += "a=rtpmap:101 telephone-event/8000\r\n"
	reply, err := bridge.Answer([]byte(offer))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(reply, []byte(" RTP/AVP 0\r\na=rtpmap:0 PCMU/8000\r\n")) ||
		!bytes.Contains(reply, []byte("a=crypto:1 "+sdesSuite+" inline:")) || bytes.Count(reply, []byte("a=crypto:")) != 1 {
		t.Fatal("expected AVP with only PCMU and one negotiated SRTP key")
	}
	// Our test phone normally offers SAVP. Its answer validator must
	// still refuse AVP even when the answer includes a valid key.
	if err := phone.Accept(reply); err == nil {
		t.Fatal("accepted an AVP answer to a SAVP offer")
	}
	if err := phone.Accept(bytes.Replace(reply, []byte("RTP/AVP"), []byte("RTP/SAVP"), 1)); err != nil {
		t.Fatal(err)
	}
	for _, s := range []*Session{phone, bridge} {
		s.mu.RLock()
		secured := s.encrypt != nil && s.decrypt != nil
		s.mu.RUnlock()
		if !secured {
			t.Fatal("missing SRTP contexts")
		}
	}
	dest := bridge.conn.LocalAddr().(*net.UDPAddr).AddrPort()
	if _, err = phone.conn.WriteToUDPAddrPort([]byte{0x80, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 7, 0xce}, dest); err != nil {
		t.Fatal(err)
	}
	frame := make([]int16, packetSamples)
	for i := range frame {
		frame[i] = 1000
	}
	for _, pair := range [][2]*Session{{phone, bridge}, {bridge, phone}} {
		if err := pair[0].WritePCM(frame); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		got, err := pair[1].ReadPCM(ctx)
		cancel()
		if err != nil || len(got) != packetSamples || got[0] != 988 {
			t.Fatal("encrypted PCMU round trip failed or a plaintext packet was accepted")
		}
	}
}

func TestHandsetAVPStillRequiresSecureKeying(t *testing.T) {
	phone, bridge := secureLoopback(t), secureLoopback(t)
	offer := strings.Replace(string(phone.Offer()), "RTP/SAVP", "RTP/AVP", 1)
	plain, _, _ := strings.Cut(offer, "a=crypto:")
	for name, body := range map[string]string{
		"no key":          plain,
		"malformed":       plain + "a=crypto:1 " + sdesSuite + " inline:bad\r\n",
		"unsupported":     strings.Replace(offer, sdesSuite, "AES_CM_128_HMAC_SHA1_32", 1),
		"unprotected":     strings.TrimSpace(offer) + " UNENCRYPTED_SRTP\r\n",
		"wrong peer":      strings.ReplaceAll(offer, "127.0.0.1", "127.0.0.2"),
		"hold":            strings.ReplaceAll(offer, "127.0.0.1", "0.0.0.0"),
		"wrong transport": strings.Replace(offer, "RTP/AVP", "UDP/TLS/RTP/SAVP", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if reply, err := bridge.Answer([]byte(body)); err == nil || reply != nil {
				t.Fatal("accepted incompatible SRTP offer")
			}
		})
	}
}

func TestOfferRejectionDoesNotExposeData(t *testing.T) {
	mustFail := secureLoopback(t)
	offer := strings.Replace(string(secureLoopback(t).Offer()), "RTP/SAVP", "RTP/AVP", 1)
	head, _, _ := strings.Cut(offer, "a=crypto:")
	for reason, body := range map[string]string{
		"audio_missing":     "",
		"sdes_missing":      head,
		"sdes_suite":        strings.Replace(offer, sdesSuite, "private-marker", 1),
		"sdes_key":          head + "a=crypto:1 " + sdesSuite + " inline:private-marker\r\n",
		"audio_peer":        strings.ReplaceAll(offer, "127.0.0.1", "127.0.0.2"),
		"audio_unspecified": strings.ReplaceAll(offer, "127.0.0.1", "0.0.0.0"),
		"audio_profile":     strings.Replace(offer, "RTP/AVP", "private-marker", 1),
	} {
		if _, err := mustFail.Answer([]byte(body)); err == nil || OfferRejection(err) != reason {
			t.Errorf("expected fixed reason %s", reason)
		}
	}
	if OfferRejection(errors.New("private-marker")) != "media_setup" {
		t.Fatal("unsafe error fallback")
	}
}
