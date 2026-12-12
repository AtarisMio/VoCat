package media

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
)

const sdesSuite = "AES_CM_128_HMAC_SHA1_80"

type sdesKey [30]byte

type descriptionRole int

const (
	remoteAnswer descriptionRole = iota
	remoteOffer
)

func (session *Session) description(cryptoTag string, payloads ...byte) []byte {
	local := session.public
	if !local.IsValid() {
		local = session.conn.LocalAddr().(*net.UDPAddr).AddrPort()
	}
	profile := "RTP/AVP"
	if session.localKey != nil {
		profile = "RTP/SAVP"
	}
	sdp := fmt.Appendf(nil, "v=0\r\n"+
		"o=- %d %d IN IP4 %s\r\n"+
		"s=VoCat\r\n"+
		"c=IN IP4 %s\r\n"+
		"t=0 0\r\n"+
		"m=audio %d %s", session.sessionID, session.sessionID, local.Addr(), local.Addr(), local.Port(), profile)
	for _, code := range payloads {
		sdp = fmt.Appendf(sdp, " %d", code)
	}
	for _, code := range payloads {
		name := "PCMA"
		if code == payloadMuLaw {
			name = "PCMU"
		}
		sdp = fmt.Appendf(sdp, "\r\na=rtpmap:%d %s/%d", code, name, clockRate)
	}
	sdp = fmt.Appendf(sdp, "\r\na=ptime:%d\r\na=sendrecv\r\n", packetTimeMS)
	if key := session.localKey; key != nil {
		sdp = fmt.Appendf(sdp, "a=crypto:%s %s inline:%s\r\n", cryptoTag, sdesSuite, base64.StdEncoding.EncodeToString(key[:]))
	}
	return sdp
}

func (s *Session) parseSDP(body []byte, role descriptionRole) (negotiation, error) {
	secure := s.localKey != nil
	type section struct {
		connection string
		direction  string
	}
	var session, audio section
	current := &session
	var media []string
	var config negotiation
	cryptoTags := make(map[uint64]bool)
	payloadMappings := make(map[string]string)

	for rawLine := range strings.SplitSeq(string(body), "\n") {
		line := strings.TrimSpace(rawLine)
		kind, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch kind {
		case "m":
			fields := strings.Fields(value)
			if media != nil || len(fields) < 4 || fields[0] != "audio" {
				return negotiation{}, errors.New("SIP requires exactly one audio stream")
			}
			media, current = fields, &audio
		case "c":
			if current.connection != "" {
				return negotiation{}, errors.New("SIP SDP contains multiple connection addresses")
			}
			current.connection = value
		case "a":
			if crypto, ok := strings.CutPrefix(value, "crypto:"); ok {
				if !secure || current != &audio {
					return negotiation{}, errors.New("unexpected SIP SRTP key")
				}
				if err := config.selectSDES(crypto, cryptoTags, role); err != nil {
					return negotiation{}, err
				}
			}
			switch value {
			case "sendrecv", "sendonly", "recvonly", "inactive":
				if current.direction != "" && current.direction != value {
					return negotiation{}, errors.New("SIP SDP contains conflicting audio directions")
				}
				current.direction = value
			default:
				if mapping, ok := strings.CutPrefix(value, "rtpmap:"); ok && current == &audio {
					fields := strings.Fields(mapping)
					if len(fields) != 2 {
						return negotiation{}, errors.New("SIP SDP contains an invalid RTP payload mapping")
					}
					if previous, exists := payloadMappings[fields[0]]; exists && !strings.EqualFold(previous, fields[1]) {
						return negotiation{}, errors.New("SIP SDP contains conflicting RTP payload mappings")
					}
					payloadMappings[fields[0]] = fields[1]
				}
			}
		}
	}

	if secure {
		if media == nil || !strings.EqualFold(media[2], "RTP/SAVP") || config.cryptoTag == "" {
			return negotiation{}, errors.New("SIP SDP did not negotiate required SDES-SRTP")
		}
	} else if media == nil || !strings.EqualFold(media[2], "RTP/AVP") {
		return negotiation{}, errors.New("SIP SDP has no RTP/AVP audio stream")
	}
	port, err := strconv.ParseUint(media[1], 10, 16)
	if err != nil || port == 0 {
		return negotiation{}, errors.New("SIP SDP has no usable audio port")
	}
	if audio.direction == "" {
		audio.direction = session.direction
	}
	if audio.direction != "" && audio.direction != "sendrecv" {
		return negotiation{}, errors.New("SIP SDP does not allow bidirectional audio")
	}
	if audio.connection == "" {
		audio.connection = session.connection
	}
	connection := strings.Fields(audio.connection)
	if len(connection) != 3 || connection[0] != "IN" || connection[1] != "IP4" {
		return negotiation{}, errors.New("SIP SDP has no IPv4 audio address")
	}
	address, err := netip.ParseAddr(connection[2])
	// A remote handset can advertise an address behind its own NAT.
	// This address never determines the destination of public SRTP.
	behindNAT := s.public.IsValid() && address.Is4() && (address.IsPrivate() || sharedIPv4.Contains(address))
	if err != nil || address != s.peer && !behindNAT {
		return negotiation{}, errors.New("SIP audio address differs from the registered peer")
	}

	config.remote = netip.AddrPortFrom(address, uint16(port))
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
		if role == remoteOffer {
			break
		}
	}
	if !config.receiveALaw && !config.receiveMuLaw {
		return negotiation{}, errors.New("SIP SDP contains no supported G.711 payload")
	}
	return config, nil
}

// An offer may propose several suites. Select only a supported, unmodified
// inline key and echo its tag. Our own offer has exactly one choice, tag 1.
func (config *negotiation) selectSDES(value string, seen map[uint64]bool, role descriptionRole) error {
	fields := strings.Fields(value)
	if len(fields) < 3 || len(fields[0]) > 9 {
		return errors.New("invalid SIP SDES proposal")
	}
	tag, err := strconv.ParseUint(fields[0], 10, 32)
	if err != nil || tag == 0 || seen[tag] {
		return errors.New("invalid or duplicate SIP SDES tag")
	}
	seen[tag] = true
	if role == remoteAnswer && (fields[0] != "1" || fields[1] != sdesSuite || len(fields) != 3) {
		return errors.New("SIP answer rejected the offered SRTP encryption profile")
	}
	if fields[1] != sdesSuite || len(fields) != 3 || config.cryptoTag != "" {
		return nil
	}
	var key sdesKey
	encoded, ok := strings.CutPrefix(fields[2], "inline:")
	if !ok || len(encoded) != base64.StdEncoding.EncodedLen(len(key)) {
		return errors.New("SIP SDP contains an invalid SRTP key")
	}
	if n, err := base64.StdEncoding.Strict().Decode(key[:], []byte(encoded)); err != nil || n != len(key) || key == (sdesKey{}) {
		return errors.New("SIP SDP contains an invalid SRTP key")
	}
	config.cryptoTag, config.remoteKey = fields[0], key
	return nil
}
