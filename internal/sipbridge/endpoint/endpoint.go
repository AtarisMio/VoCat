// Package endpoint implements the SIP signaling leg of the VoCat bridge.
package endpoint

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emiago/sipgo"
	"github.com/emiago/sipgo/sip"
)

var (
	// ErrDeclined means the handset explicitly refused the call.
	ErrDeclined        = errors.New("handset declined call")
	extensionPattern   = regexp.MustCompile(`^[0-9]{1,16}$`)
	callerPattern      = regexp.MustCompile(`^\+?[0-9]{1,32}$`)
	contactUserPattern = regexp.MustCompile(`^[A-Za-z0-9_.!~*'()+%&=$-]{1,128}$`)
	transportLog       = slog.New(slog.DiscardHandler)
)

func init() {
	// SIPgo's custom TLS transport initializes its logger from the package
	// default. Its raw parser errors may contain Digest or SRTP credentials.
	sip.SetDefaultLogger(transportLog)
}

type Config struct {
	Listen    netip.AddrPort
	Allowed   netip.Prefix
	Extension string
	Password  string
	// DigestHA1 is the hex-encoded MD5 hash of extension:VoCat:password.
	// It can be configured in place of Password.
	DigestHA1 string
	TLS       *TLSConfig
	// PublicMTLS admits public IPv4 peers in addition to Allowed. Requires
	// a configured TLS server name and mandatory client authentication.
	PublicMTLS bool
	// Additional maps each secondary extension to its own Digest HA1.
	Additional     map[string]string
	DisablePrimary bool
	// OnInvite is called only for authenticated requests from a registered flow.
	OnInvite func(context.Context, IncomingInvite)
}

// IncomingInvite is an authenticated, phone-originated call request.
// The handler owns the call until it rejects it or the established dialog ends.
type IncomingInvite struct {
	Extension string
	Number    string
	Peer      netip.Addr
	SDP       []byte
	// Current verifies that the authenticated registration still exists.
	// Check it when reserving the dial route after a settings update.
	Current func() bool
	Answer  func([]byte) (done <-chan struct{}, hangup func(), err error)
	Reject  func(int)
	Ringing func()
}

// Verifier returns the normalized Digest HA1 used for handset authentication.
func (cfg Config) Verifier() (string, error) {
	return digestVerifier(cfg)
}

// Binding identifies the registered phone's observed source address.
type Binding struct {
	IP        netip.Addr
	extension string
	peer      netip.AddrPort
	user      string
	sipTLS    bool
	flow      *tlsFlow
	// A refresh preserves the binding. Unregistering and then registering
	// again on the same connection must not revive pending calls.
	registeredAt time.Time
}

// RegisteredAt identifies the start of this binding. A routine REGISTER
// refresh keeps the same timestamp.
func (b Binding) RegisteredAt() time.Time { return b.registeredAt }

type registration struct {
	binding Binding
	contact *sip.ContactHeader
	expiry  time.Time
	callID  string
	cseq    uint32
}

type Endpoint struct {
	address   netip.AddrPort
	hostname  string
	transport string
	sourcePolicy
	onInvite func(context.Context, IncomingInvite)
	client   *sipgo.Client
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	logger   *slog.Logger

	mu        sync.Mutex
	extension string
	verifiers map[string]string
	auth      map[string]nonce
	bindings  map[string][]*registration
	dialogs   map[string]*Dialog
}

func (cfg Config) accountVerifiers() (map[string]string, error) {
	if !extensionPattern.MatchString(cfg.Extension) {
		return nil, errors.New("SIP extension must contain 1 to 16 decimal digits")
	}
	ha1, err := cfg.Verifier()
	if err != nil {
		return nil, err
	}
	verifiers := make(map[string]string, len(cfg.Additional)+1)
	if !cfg.DisablePrimary {
		verifiers[cfg.Extension] = ha1
	}
	for ext, raw := range cfg.Additional {
		if ext == cfg.Extension || !extensionPattern.MatchString(ext) {
			return nil, errors.New("invalid or duplicate SIP extension")
		}
		verifier, err := (Config{Extension: ext, DigestHA1: raw}).Verifier()
		if err != nil {
			return nil, err
		}
		verifiers[ext] = verifier
	}
	return verifiers, nil
}

// ReplaceAccounts atomically updates only extension credentials and the
// primary account. Callers must serialize account changes with call setup.
// Existing TLS connections, unchanged registrations and their nonces survive.
func (e *Endpoint) ReplaceAccounts(cfg Config) error {
	verifiers, err := cfg.accountVerifiers()
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.ctx.Err(); err != nil {
		return err
	}
	for extension := range e.bindings {
		if verifiers[extension] != e.verifiers[extension] {
			delete(e.bindings, extension)
		}
	}
	for key, issued := range e.auth {
		if verifiers[issued.extension] != e.verifiers[issued.extension] {
			delete(e.auth, key)
		}
	}
	e.extension, e.verifiers = cfg.Extension, verifiers
	return nil
}

// Start opens the configured SIP listener. Canceling ctx closes it and the
// endpoint's dialogs.
func Start(ctx context.Context, cfg Config, logger *slog.Logger) (*Endpoint, error) {
	if !cfg.Listen.Addr().Is4() || cfg.Listen.Addr().IsUnspecified() || cfg.Listen.Addr().IsMulticast() {
		return nil, errors.New("SIP listener requires a specific IPv4 address")
	}
	policy, err := cfg.sourcePolicy()
	if err != nil {
		return nil, err
	}
	verifiers, err := cfg.accountVerifiers()
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	var address netip.AddrPort
	var socket interface{ Close() error }
	var serve func(*sipgo.Server) error
	hostname, transport := cfg.Listen.Addr().String(), "UDP"
	transportOptions := []sip.TransportLayerOption{sip.WithTransportLayerLogger(transportLog)}
	if cfg.TLS != nil {
		config, err := cfg.TLS.serverConfig()
		if err != nil {
			return nil, err
		}
		listener, err := net.ListenTCP("tcp4", net.TCPAddrFromAddrPort(cfg.Listen))
		if err != nil {
			return nil, fmt.Errorf("listen for SIP TLS: %w", err)
		}
		address = listener.Addr().(*net.TCPAddr).AddrPort()
		tlsListener := tlsFlowListener{Listener: tls.NewListener(listener, config), sourcePolicy: policy}
		socket, transport = tlsListener, "TLS"
		serve = func(server *sipgo.Server) error { return server.ServeTLS(tlsListener) }
		transportOptions = append(transportOptions, reuseOnlyTLS())
		if cfg.TLS.ServerName != "" {
			hostname = cfg.TLS.ServerName
		}
	} else {
		conn, err := net.ListenUDP("udp4", net.UDPAddrFromAddrPort(cfg.Listen))
		if err != nil {
			return nil, fmt.Errorf("listen for LAN SIP: %w", err)
		}
		address, socket = conn.LocalAddr().(*net.UDPAddr).AddrPort(), conn
		serve = func(server *sipgo.Server) error { return server.ServeUDP(conn) }
	}
	ua, err := sipgo.NewUA(sipgo.WithUserAgent("VoCat"),
		sipgo.WithUserAgentHostname(hostname),
		sipgo.WithUserAgentTransportLayerOptions(transportOptions...),
		sipgo.WithUserAgentTransactionLayerOptions(sip.WithTransactionLayerLogger(logger),
			sip.WithTransactionLayerTerminateOnConnClose()))
	if err != nil {
		_ = socket.Close()
		return nil, err
	}
	client, err := sipgo.NewClient(ua, sipgo.WithClientConnectionAddr(address.String()),
		sipgo.WithClientAddr(net.JoinHostPort(hostname, strconv.Itoa(int(address.Port())))),
		sipgo.WithClientNAT(), sipgo.WithClientLogger(logger))
	if err != nil {
		_ = socket.Close()
		_ = ua.Close()
		return nil, err
	}
	server, err := sipgo.NewServer(ua, sipgo.WithServerLogger(logger))
	if err != nil {
		_ = socket.Close()
		_ = ua.Close()
		return nil, err
	}

	ctx, end := context.WithCancel(ctx)
	e := &Endpoint{
		address: address, hostname: hostname, transport: transport, sourcePolicy: policy,
		extension: cfg.Extension, verifiers: verifiers, onInvite: cfg.OnInvite, bindings: make(map[string][]*registration),
		client: client, ctx: ctx, cancel: end, done: make(chan struct{}), logger: logger,
		auth: make(map[string]nonce), dialogs: make(map[string]*Dialog),
	}
	server.OnRegister(e.register)
	server.OnOptions(e.options)
	server.OnBye(e.receiveBye)
	server.OnInvite(e.receiveInvite)
	server.OnAck(e.receiveAck)
	// sipgo handles matched CANCEL requests inside the INVITE transaction.
	server.OnCancel(func(req *sip.Request, tx sip.ServerTransaction) {
		e.respond(req, tx, 481, "Call/Transaction Does Not Exist")
	})
	closeSocket := sync.OnceFunc(func() { _ = socket.Close() })
	stop := context.AfterFunc(ctx, closeSocket)
	go func() {
		defer close(e.done)
		defer ua.Close()
		defer closeSocket()
		defer stop()
		defer end()
		if err := serve(server); err != nil && ctx.Err() == nil {
			logger.Error("LAN SIP listener stopped", "error", err)
		}
	}()
	return e, nil
}

// Close waits for the listener and its accepted connections to close so that
// a replacement endpoint can bind the same port immediately.
func (e *Endpoint) Close() {
	e.cancel()
	<-e.done
}

// Done closes after the endpoint has released its listener and SIP transports.
func (e *Endpoint) Done() <-chan struct{} { return e.done }

// Secure reports whether the handset transport uses TLS.
func (e *Endpoint) Secure() bool { return e.transport == "TLS" }

// Lookup returns the newest unexpired registration on the primary extension.
func (e *Endpoint) Lookup() (Binding, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lookupLocked(e.extension)
}

// LookupExtension returns the newest binding for one account. A missing account
// never falls back to the primary handset.
func (e *Endpoint) LookupExtension(extension string) (Binding, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lookupLocked(extension)
}

// LookupExtensions snapshots all live transports on one SIP account, newest
// binding first. A REGISTER refresh neither reorders nor replaces a binding.
func (e *Endpoint) LookupExtensions(extension string) []Binding {
	e.mu.Lock()
	defer e.mu.Unlock()
	regs := e.registrationsLocked(extension, time.Now())
	bindings := make([]Binding, len(regs))
	for i, reg := range regs {
		bindings[i] = reg.binding
	}
	return bindings
}

func (e *Endpoint) current(binding Binding) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	reg := e.flowLocked(binding.extension, binding.peer, binding.flow, time.Now())
	return reg != nil && reg.binding == binding
}

func (e *Endpoint) lookupLocked(extension string) (Binding, bool) {
	regs := e.registrationsLocked(extension, time.Now())
	if len(regs) == 0 {
		return Binding{}, false
	}
	return regs[0].binding, true
}

// Registrations are scoped to an authenticated transport, not the advertised
// Contact address. Phones behind a NAT often send identical Contacts.
func (e *Endpoint) flowLocked(extension string, peer netip.AddrPort, flow *tlsFlow, now time.Time) *registration {
	for _, reg := range e.registrationsLocked(extension, now) {
		if reg.binding.peer == peer && reg.binding.flow == flow {
			return reg
		}
	}
	return nil
}

func (e *Endpoint) registrationsLocked(extension string, now time.Time) []*registration {
	if e.ctx.Err() != nil {
		return nil
	}
	regs := slices.DeleteFunc(e.bindings[extension], func(reg *registration) bool {
		return !now.Before(reg.expiry) || !e.bindingActive(reg.binding)
	})
	if len(regs) == 0 {
		delete(e.bindings, extension)
	} else {
		e.bindings[extension] = regs
	}
	return regs
}

func (e *Endpoint) bindingActive(binding Binding) bool {
	if !e.Secure() {
		return true
	}
	conn, err := e.client.TransportLayer().GetConnection(e.transport, binding.peer.String())
	if err != nil {
		return false
	}
	defer conn.TryClose()
	return binding.flow != nil && connectionTLSFlow(conn) == binding.flow
}

func (e *Endpoint) localURI(user string) sip.Uri {
	return sip.Uri{Scheme: "sip", User: user, Host: e.hostname}
}

func (e *Endpoint) addressRequest(req *sip.Request, peer netip.AddrPort) {
	req.SetTransport(e.transport)
	req.SetDestination(peer.String())
}

// Direct SIP-over-TLS handsets such as baresip route ACK and BYE via
// sip:...;transport=tls. Preserve explicit SIPS requirements (RFC 5630).
// This choice never changes the authenticated connection or transport.
func (e *Endpoint) sipOverTLS(req *sip.Request) bool {
	if !e.Secure() || strings.EqualFold(req.Recipient.Scheme, "sips") {
		return false
	}
	if route := req.RecordRoute(); route != nil && strings.EqualFold(route.Address.Scheme, "sips") {
		return false
	}
	contact := req.Contact()
	return contact != nil && strings.EqualFold(contact.Address.Scheme, "sip")
}

func (e *Endpoint) dialogURI(host string, port uint16, user string, sipTLS bool) sip.Uri {
	uri := sip.Uri{Scheme: "sip", User: user, Host: host, Port: int(port)}
	if e.Secure() {
		if sipTLS {
			uri.UriParams.Add("transport", "tls")
		} else {
			uri.Scheme = "sips"
		}
	}
	return uri
}

func (e *Endpoint) dialogContact(extension string, sipTLS bool) *sip.ContactHeader {
	return &sip.ContactHeader{Address: e.dialogURI(e.hostname, e.address.Port(), extension, sipTLS)}
}

func (e *Endpoint) remoteURI(peer netip.AddrPort, user string, sipTLS bool) sip.Uri {
	return e.dialogURI(peer.Addr().String(), peer.Port(), user, sipTLS)
}

func contactUser(contact *sip.ContactHeader, fallback string) string {
	if contact != nil && contactUserPattern.MatchString(contact.Address.User) {
		return contact.Address.User
	}
	return fallback
}

func (e *Endpoint) allowedSource(req *sip.Request) (netip.AddrPort, bool) {
	peer, err := netip.ParseAddrPort(req.Source())
	return peer, err == nil && e.allows(peer)
}

func (e *Endpoint) response(req *sip.Request, status int, reason string) *sip.Response {
	res := sip.NewResponseFromRequest(req, status, reason, nil)
	res.SetDestination(req.Source())
	return res
}

func (e *Endpoint) respond(req *sip.Request, tx sip.ServerTransaction, status int, reason string) {
	if tx != nil {
		e.send(tx, e.response(req, status, reason))
	}
}

func (e *Endpoint) send(tx sip.ServerTransaction, response *sip.Response) {
	if err := tx.Respond(response); err != nil {
		e.logger.Debug("could not send LAN SIP response", "status", response.StatusCode, "error", err)
	}
}

func (e *Endpoint) options(req *sip.Request, tx sip.ServerTransaction) {
	if _, allowed := e.allowedSource(req); !allowed {
		e.respond(req, tx, 403, "Forbidden")
		return
	}
	res := e.response(req, 200, "OK")
	allow := "REGISTER, OPTIONS, BYE"
	if e.onInvite != nil {
		allow += ", INVITE, ACK, CANCEL"
	}
	res.AppendHeader(sip.NewHeader("Allow", allow))
	e.send(tx, res)
}

const defaultExpiry = 600

func expires(req *sip.Request, contact *sip.ContactHeader) (int, error) {
	value := strconv.Itoa(defaultExpiry)
	if h := req.GetHeader("Expires"); h != nil {
		value = h.Value()
	}
	if contact != nil {
		if raw, ok := contact.Params.Get("expires"); ok {
			value = raw
		}
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return 0, errors.New("invalid registration interval")
	}
	return min(n, defaultExpiry), nil
}
