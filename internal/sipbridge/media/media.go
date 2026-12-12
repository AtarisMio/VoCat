// Package media carries 8 kHz, mono G.711 audio for a SIP call.
package media

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"sync"

	"github.com/pion/srtp/v3"

	"vocat/internal/g711"
	"vocat/internal/netguard"
)

const (
	rtpHeaderSize = 12
	clockRate     = 8000
	packetTimeMS  = 20
	packetSamples = clockRate * packetTimeMS / 1000
	payloadMuLaw  = 0
	payloadALaw   = 8
)

type negotiation struct {
	remote       netip.AddrPort
	sendPayload  byte
	receiveALaw  bool
	receiveMuLaw bool
	remoteKey    sdesKey
	cryptoTag    string
	avpWithSDES  bool // answer an RFC 8643 offer without changing the SRTP policy
}

func (config negotiation) accepts(payload byte) bool {
	return (payload == payloadALaw && config.receiveALaw) || (payload == payloadMuLaw && config.receiveMuLaw)
}

// Session is one UDP RTP stream between VoCat and a registered SIP peer.
type Session struct {
	conn      *net.UDPConn
	listen    netip.AddrPort
	peer      netip.Addr
	public    netip.AddrPort // mapped address advertised only for public SRTP
	sessionID uint64
	localKey  *sdesKey

	mu          sync.RWMutex
	config      negotiation
	destination netip.AddrPort // fixed by LAN SDP or learned from authenticated public SRTP
	encrypt     *srtp.Context
	decrypt     *srtp.Context

	writeMu   sync.Mutex
	pending   [packetSamples]int16
	buffered  int
	sequence  uint16
	timestamp uint32
	ssrc      uint32
	started   bool

	publicReady chan struct{}
	frames      chan []int16
	closed      chan struct{}
	closeOnce   sync.Once
	closeErr    error
}

// Open binds a fresh RTP socket on the interface shared with the peer.
func Open(local netip.Addr, peer netip.Addr) (*Session, error) {
	return open(local, peer, netip.AddrPort{}, false)
}

// OpenSecure offers only SRTP and generates fresh SDES key material for this call.
// The SDP must travel over authenticated TLS because it contains the key.
func OpenSecure(local, peer netip.Addr) (*Session, error) {
	return open(local, peer, netip.AddrPort{}, true)
}

var sharedIPv4 = netip.MustParsePrefix("100.64.0.0/10")

// OpenPublicSecure binds the UDP port forwarded to this host and publishes
// the router's outside address in SDP. The peer must be the source IP of the
// authenticated SIP connection. Its first authenticated audio packet selects
// the translated return port. No media is sent to a client-supplied SDP address.
func OpenPublicSecure(local, peer, advertised netip.Addr, port uint16) (*Session, error) {
	session, err := PreparePublicSecure(local, peer, advertised, port)
	if err != nil {
		return nil, err
	}
	return session.start()
}

// PreparePublicSecure creates an independent SDES offer for a ringing leg.
// All public legs advertise the same forwarded port, but only a leg with a
// valid SDP answer attempts to bind it. The OS grants one exclusive socket.
func PreparePublicSecure(local, peer, advertised netip.Addr, port uint16) (*Session, error) {
	if port == 0 || !netguard.IsPublicIPv4(advertised) || !local.Is4() || !(local.IsPrivate() || local.IsLoopback()) {
		return nil, errors.New("public SIP media requires a private IPv4 listener, external IPv4 address and fixed port")
	}
	if !netguard.IsPublicIPv4(peer) && !(local.IsLoopback() && peer.Is4() && peer.IsLoopback()) {
		return nil, errors.New("invalid public SIP media peer")
	}
	return prepare(local, peer, netip.AddrPortFrom(advertised, port), true)
}

func open(local, peer netip.Addr, public netip.AddrPort, secure bool) (*Session, error) {
	session, err := prepare(local, peer, public, secure)
	if err != nil {
		return nil, err
	}
	return session.start()
}

// Called once before publication, or under session.mu on an incoming call.
func (session *Session) start() (*Session, error) {
	conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(session.listen))
	if err != nil {
		return nil, fmt.Errorf("listen for SIP RTP: %w", err)
	}
	session.conn = conn
	go session.receive()
	return session, nil
}

func prepare(local, peer netip.Addr, public netip.AddrPort, secure bool) (*Session, error) {
	if !public.IsValid() {
		if err := checkLocalPeer(local, peer); err != nil {
			return nil, err
		}
	}
	var key *sdesKey
	if secure {
		key = new(sdesKey)
		if _, err := rand.Read(key[:]); err != nil {
			return nil, fmt.Errorf("generate SIP SRTP key: %w", err)
		}
	}
	var seed [18]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return nil, fmt.Errorf("seed SIP RTP session: %w", err)
	}
	session := &Session{
		listen:    netip.AddrPortFrom(local, public.Port()),
		peer:      peer,
		public:    public,
		sessionID: binary.BigEndian.Uint64(seed[10:]) >> 1,
		localKey:  key,
		sequence:  binary.BigEndian.Uint16(seed[:2]),
		timestamp: binary.BigEndian.Uint32(seed[2:6]),
		ssrc:      binary.BigEndian.Uint32(seed[6:10]),
		frames:    make(chan []int16, 16),
		closed:    make(chan struct{}),
	}
	if public.IsValid() {
		session.publicReady = make(chan struct{})
	}
	return session, nil
}

func checkLocalPeer(local, peer netip.Addr) error {
	if !isUnicastIPv4(local) || !isUnicastIPv4(peer) {
		return errors.New("SIP RTP requires unicast IPv4 addresses")
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return fmt.Errorf("inspect SIP RTP listening network: %w", err)
	}
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.String())
		if err != nil || prefix.Addr() != local || !prefix.Contains(peer) {
			continue
		}
		if prefix.Bits() < 31 {
			peerBytes := peer.As4()
			networkBytes := prefix.Masked().Addr().As4()
			peerHost := binary.BigEndian.Uint32(peerBytes[:]) - binary.BigEndian.Uint32(networkBytes[:])
			broadcastHost := ^uint32(0) >> prefix.Bits()
			if peerHost == 0 || peerHost == broadcastHost {
				continue
			}
		}
		return nil
	}
	return fmt.Errorf("SIP RTP peer %s is outside the local subnet of %s", peer, local)
}

func isUnicastIPv4(addr netip.Addr) bool {
	return addr.Is4() && (addr.IsGlobalUnicast() || addr.IsLoopback() || addr.IsLinkLocalUnicast())
}

// Offer returns the SDP offer for this session.
func (session *Session) Offer() []byte {
	return session.description(negotiation{cryptoTag: "1"}, payloadALaw, payloadMuLaw)
}

// Accept validates the answer and configures the negotiated media.
func (session *Session) Accept(answer []byte) error {
	config, err := session.parseSDP(answer, remoteAnswer)
	if err != nil {
		return err
	}
	return session.configure(config)
}

// Answer validates a handset offer and selects one bidirectional G.711 codec.
// A secure session only accepts SDES-SRTP. Its answer carries a fresh media
// key and must be sent on the authenticated TLS flow.
func (session *Session) Answer(offer []byte) ([]byte, error) {
	config, err := session.parseSDP(offer, remoteOffer)
	if err != nil {
		return nil, err
	}
	if err := session.configure(config); err != nil {
		return nil, err
	}
	return session.description(config, config.sendPayload), nil
}

func (session *Session) configure(config negotiation) error {
	session.mu.Lock()
	defer session.mu.Unlock()
	select {
	case <-session.closed:
		return net.ErrClosed
	default:
	}
	if session.config.remote.IsValid() {
		if session.config != config {
			return errors.New("SIP RTP is already negotiated")
		}
		return nil
	}
	if session.localKey != nil {
		if *session.localKey == config.remoteKey {
			return errors.New("SIP peer reused the local SRTP key")
		}
		const profile = srtp.ProtectionProfileAes128CmHmacSha1_80
		out, err := srtp.CreateContext(session.localKey[:16], session.localKey[16:], profile)
		if err != nil {
			return fmt.Errorf("initialize outbound SRTP: %w", err)
		}
		in, err := srtp.CreateContext(config.remoteKey[:16], config.remoteKey[16:], profile, srtp.SRTPReplayProtection(128))
		if err != nil {
			return fmt.Errorf("initialize inbound SRTP: %w", err)
		}
		session.encrypt, session.decrypt = out, in
	}
	if session.conn == nil {
		if _, err := session.start(); err != nil {
			return err
		}
	}
	session.config = config
	if !session.public.IsValid() {
		session.destination = config.remote
	}
	return nil
}

// PublicMediaReady closes after authenticated audio establishes the public
// return path. LAN sessions use SDP directly and return nil.
func (session *Session) PublicMediaReady() <-chan struct{} { return session.publicReady }

// ReadPCM returns the next received mono frame as signed 8 kHz PCM.
func (session *Session) ReadPCM(ctx context.Context) ([]int16, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-session.closed:
		return nil, io.EOF
	case samples, ok := <-session.frames:
		if !ok {
			return nil, io.EOF
		}
		return samples, nil
	}
}

// WritePCM sends complete 20 ms frames, retaining a partial frame for the next write.
func (session *Session) WritePCM(samples []int16) error {
	select {
	case <-session.closed:
		return net.ErrClosed
	default:
	}
	session.mu.RLock()
	config, encrypt, destination := session.config, session.encrypt, session.destination
	session.mu.RUnlock()
	if !config.remote.IsValid() {
		return errors.New("SIP RTP is not negotiated")
	}

	if !destination.IsValid() {
		// Never buffer or send early media to a guessed NAT mapping.
		return nil
	}

	session.writeMu.Lock()
	defer session.writeMu.Unlock()
	encode := g711.EncodeMuLaw
	if config.sendPayload == payloadALaw {
		encode = g711.EncodeALaw
	}
	for len(samples) > 0 {
		copied := copy(session.pending[session.buffered:], samples)
		session.buffered += copied
		samples = samples[copied:]
		if session.buffered != packetSamples {
			continue
		}

		var packet [rtpHeaderSize + packetSamples]byte
		packet[0], packet[1] = 0x80, config.sendPayload
		if !session.started {
			packet[1] |= 0x80
		}
		binary.BigEndian.PutUint16(packet[2:4], session.sequence)
		binary.BigEndian.PutUint32(packet[4:8], session.timestamp)
		binary.BigEndian.PutUint32(packet[8:12], session.ssrc)
		for index, sample := range session.pending {
			packet[rtpHeaderSize+index] = encode(sample)
		}
		wire := packet[:]
		if encrypt != nil {
			var err error
			wire, err = encrypt.EncryptRTP(nil, wire, nil)
			if err != nil {
				return fmt.Errorf("encrypt SIP SRTP: %w", err)
			}
		}
		if _, err := session.conn.WriteToUDPAddrPort(wire, destination); err != nil {
			return fmt.Errorf("send SIP RTP: %w", err)
		}
		session.buffered = 0
		session.started = true
		session.sequence++
		session.timestamp += packetSamples
	}
	return nil
}

func (session *Session) receive() {
	defer close(session.frames)
	var packet [65536]byte
	for {
		n, source, err := session.conn.ReadFromUDPAddrPort(packet[:])
		if err != nil {
			return
		}
		session.mu.RLock()
		config, decrypt, destination := session.config, session.decrypt, session.destination
		session.mu.RUnlock()
		if destination.IsValid() {
			if source != destination {
				continue
			}
		} else if decrypt == nil || !session.public.IsValid() || source.Addr() != session.peer || source.Port() == 0 {
			continue
		}
		wire := packet[:n]
		if decrypt != nil {
			wire, err = decrypt.DecryptRTP(nil, wire, nil)
			if err != nil {
				continue
			}
		}
		payloadType, payload := parseRTP(wire)
		if len(payload) == 0 || !config.accepts(payloadType) {
			continue
		}
		// receive is the sole receiver. A well-formed, authenticated frame
		// on the negotiated codec pins this endpoint for the entire call.
		if !destination.IsValid() {
			session.mu.Lock()
			session.destination = source
			close(session.publicReady)
			session.mu.Unlock()
		}
		decode := g711.DecodeMuLaw
		if payloadType == payloadALaw {
			decode = g711.DecodeALaw
		}
		samples := make([]int16, len(payload))
		for index, sample := range payload {
			samples[index] = decode(sample)
		}

		select {
		case session.frames <- samples:
			continue
		default:
		}
		// Drop an old frame if the consumer is falling behind live audio.
		select {
		case <-session.frames:
		default:
		}
		session.frames <- samples
	}
}

func parseRTP(packet []byte) (byte, []byte) {
	if len(packet) < rtpHeaderSize || packet[0]>>6 != 2 {
		return 0, nil
	}
	header := rtpHeaderSize + int(packet[0]&0x0f)*4
	if packet[0]&0x10 != 0 {
		if len(packet) < header+4 {
			return 0, nil
		}
		header += 4 + int(binary.BigEndian.Uint16(packet[header+2:header+4]))*4
	}
	end := len(packet)
	if packet[0]&0x20 != 0 {
		padding := int(packet[end-1])
		if padding == 0 {
			return 0, nil
		}
		end -= padding
	}
	if header >= end {
		return 0, nil
	}
	return packet[1] & 0x7f, packet[header:end]
}

// Close stops the RTP stream and releases its UDP socket.
func (session *Session) Close() error {
	session.closeOnce.Do(func() {
		session.mu.Lock()
		defer session.mu.Unlock()
		close(session.closed)
		if session.conn != nil {
			session.closeErr = session.conn.Close()
		}
	})
	return session.closeErr
}
