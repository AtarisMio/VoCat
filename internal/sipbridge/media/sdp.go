package media

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

const sdesSuite = "AES_CM_128_HMAC_SHA1_80"

type sdesKey [30]byte

func makeOffer(local netip.Addr, port int, sessionID uint64, key *sdesKey) []byte {
	profile := "RTP/AVP"
	if key != nil {
		profile = "RTP/SAVP"
	}
	offer := fmt.Appendf(nil, "v=0\r\n"+
		"o=- %d %d IN IP4 %s\r\n"+
		"s=VoCat\r\n"+
		"c=IN IP4 %s\r\n"+
		"t=0 0\r\n"+
		"m=audio %d %s 8 0\r\n"+
		"a=rtpmap:8 PCMA/%d\r\n"+
		"a=rtpmap:0 PCMU/%d\r\n"+
		"a=ptime:%d\r\n"+
		"a=sendrecv\r\n", sessionID, sessionID, local, local, port, profile, clockRate, clockRate, packetTimeMS)
	if key != nil {
		offer = fmt.Appendf(offer, "a=crypto:1 %s inline:%s\r\n", sdesSuite, base64.StdEncoding.EncodeToString(key[:]))
	}
	return offer
}

func parseAnswer(answer []byte, peer netip.Addr, secure bool) (negotiation, error) {
	type section struct {
		connection string
		direction  string
	}
	var session, audio section
	current := &session
	var media []string
	var remoteKey sdesKey
	var cryptoSeen bool
	payloadMappings := make(map[string]string)

	for rawLine := range strings.SplitSeq(string(answer), "\n") {
		line := strings.TrimSpace(rawLine)
		kind, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch kind {
		case "m":
			current = nil
			fields := strings.Fields(value)
			if len(fields) > 0 && fields[0] == "audio" {
				if media != nil {
					return negotiation{}, errors.New("SIP answer has more than one audio stream")
				}
				media = fields
				current = &audio
			}
		case "c":
			if current != nil {
				current.connection = value
			}
		case "a":
			if current == nil {
				continue
			}
			if crypto, ok := strings.CutPrefix(value, "crypto:"); ok && secure && current == &audio {
				if cryptoSeen {
					return negotiation{}, errors.New("SIP answer selects more than one SRTP key")
				}
				var err error
				remoteKey, err = parseSDESKey(crypto)
				if err != nil {
					return negotiation{}, err
				}
				cryptoSeen = true
			}
			switch value {
			case "sendrecv", "sendonly", "recvonly", "inactive":
				current.direction = value
			default:
				if mapping, ok := strings.CutPrefix(value, "rtpmap:"); ok && current == &audio {
					fields := strings.Fields(mapping)
					if len(fields) != 2 {
						return negotiation{}, errors.New("SIP answer contains an invalid RTP payload mapping")
					}
					if previous, exists := payloadMappings[fields[0]]; exists && !strings.EqualFold(previous, fields[1]) {
						return negotiation{}, errors.New("SIP answer contains conflicting RTP payload mappings")
					}
					payloadMappings[fields[0]] = fields[1]
				}
			}
		}
	}

	if secure {
		if len(media) < 4 || !strings.EqualFold(media[2], "RTP/SAVP") || !cryptoSeen {
			return negotiation{}, errors.New("SIP answer did not negotiate required SDES-SRTP")
		}
	} else if len(media) < 4 || !strings.EqualFold(media[2], "RTP/AVP") {
		return negotiation{}, errors.New("SIP answer has no RTP/AVP audio stream")
	}
	port, err := strconv.ParseUint(media[1], 10, 16)
	if err != nil || port == 0 {
		return negotiation{}, errors.New("SIP answer rejected the audio port")
	}
	if audio.direction == "" {
		audio.direction = session.direction
	}
	if audio.direction != "" && audio.direction != "sendrecv" {
		return negotiation{}, errors.New("SIP answer does not allow bidirectional audio")
	}
	if audio.connection == "" {
		audio.connection = session.connection
	}
	connection := strings.Fields(audio.connection)
	if len(connection) != 3 || connection[0] != "IN" || connection[1] != "IP4" {
		return negotiation{}, errors.New("SIP answer has no IPv4 audio address")
	}
	address, err := netip.ParseAddr(connection[2])
	if err != nil || address != peer {
		return negotiation{}, errors.New("SIP answer audio address differs from the registered peer")
	}

	config := negotiation{remote: netip.AddrPortFrom(address, uint16(port)), remoteKey: remoteKey}
	for _, payload := range media[3:] {
		var code byte
		var name string
		switch payload {
		case "0":
			code, name = payloadMuLaw, "PCMU"
		case "8":
			code, name = payloadALaw, "PCMA"
		default:
			continue
		}
		if mapped, ok := payloadMappings[payload]; ok {
			format := fmt.Sprintf("%s/%d", name, clockRate)
			if !strings.EqualFold(mapped, format) && !strings.EqualFold(mapped, format+"/1") {
				continue
			}
		}
		if !config.receiveALaw && !config.receiveMuLaw {
			config.sendPayload = code
		}
		if code == payloadALaw {
			config.receiveALaw = true
		} else {
			config.receiveMuLaw = true
		}
	}
	if !config.receiveALaw && !config.receiveMuLaw {
		return negotiation{}, errors.New("SIP answer contains no supported G.711 payload")
	}
	return config, nil
}

func parseSDESKey(value string) (sdesKey, error) {
	var key sdesKey
	fields := strings.Fields(value)
	if len(fields) != 3 || fields[0] != "1" || fields[1] != sdesSuite {
		return key, errors.New("SIP answer rejected the offered SRTP encryption profile")
	}
	encoded, ok := strings.CutPrefix(fields[2], "inline:")
	if !ok || len(encoded) != base64.StdEncoding.EncodedLen(len(key)) {
		return key, errors.New("SIP answer contains an invalid SRTP key")
	}
	if n, err := base64.StdEncoding.Strict().Decode(key[:], []byte(encoded)); err != nil || n != len(key) || key == (sdesKey{}) {
		return sdesKey{}, errors.New("SIP answer contains an invalid SRTP key")
	}
	return key, nil
}
