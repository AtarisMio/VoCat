// Package endpoint implements the LAN SIP signaling leg of the VoCat bridge.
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
	"strconv"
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
}

// Binding identifies the registered phone's observed source address.
type Binding struct {
	IP   netip.Addr
	peer netip.AddrPort
	user string
	flow *tlsFlow
}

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
	allowed   netip.Prefix
	extension string
	ha1       string
	client    *sipgo.Client
	ctx       context.Context
	logger    *slog.Logger

	mu      sync.Mutex
	auth    map[string]nonce
	binding *registration
	dialogs map[string]*Dialog
}

// Start opens the configured SIP listener. Canceling ctx closes it and the
// endpoint's dialogs.
func Start(ctx context.Context, cfg Config, logger *slog.Logger) (*Endpoint, error) {
	if !cfg.Listen.Addr().Is4() || cfg.Listen.Addr().IsUnspecified() || cfg.Listen.Addr().IsMulticast() {
		return nil, errors.New("SIP listener requires a specific IPv4 address")
	}
	if !cfg.Allowed.IsValid() || !cfg.Allowed.Addr().Is4() || cfg.Allowed.Bits() == 0 {
		return nil, errors.New("SIP listener requires an allowed IPv4 prefix")
	}
	if !extensionPattern.MatchString(cfg.Extension) {
		return nil, errors.New("SIP extension must contain 1 to 16 decimal digits")
	}
	ha1, err := digestVerifier(cfg)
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
		tlsListener := tlsFlowListener{Listener: tls.NewListener(listener, config), allowed: cfg.Allowed}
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
		address: address, hostname: hostname, transport: transport, allowed: cfg.Allowed, extension: cfg.Extension, ha1: ha1,
		client: client, ctx: ctx, logger: logger,
		auth: make(map[string]nonce), dialogs: make(map[string]*Dialog),
	}
	server.OnRegister(e.register)
	server.OnOptions(e.options)
	server.OnBye(e.receiveBye)
	server.OnInvite(func(req *sip.Request, tx sip.ServerTransaction) {
		e.respond(req, tx, 403, "Forbidden")
	})
	server.OnAck(func(*sip.Request, sip.ServerTransaction) {})
	go func() {
		defer end()
		defer ua.Close()
		stop := context.AfterFunc(ctx, func() { _ = socket.Close() })
		defer stop()
		if err := serve(server); err != nil && ctx.Err() == nil {
			logger.Error("LAN SIP listener stopped", "error", err)
		}
	}()
	return e, nil
}

// Secure reports whether the handset transport requires mutual TLS.
func (e *Endpoint) Secure() bool { return e.transport == "TLS" }

// Lookup returns the current unexpired handset registration.
func (e *Endpoint) Lookup() (Binding, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	active := e.registrationLocked(time.Now())
	if active == nil || e.ctx.Err() != nil {
		return Binding{}, false
	}
	return active.binding, true
}

func (e *Endpoint) registrationLocked(now time.Time) *registration {
	if e.binding != nil && (!now.Before(e.binding.expiry) || !e.bindingActive(e.binding.binding)) {
		e.binding = nil
	}
	return e.binding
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

func (e *Endpoint) remoteURI(peer netip.AddrPort, user string) sip.Uri {
	uri := sip.Uri{Scheme: "sip", User: user, Host: peer.Addr().String(), Port: int(peer.Port())}
	if e.Secure() {
		uri.Scheme = "sips"
	}
	return uri
}

func contactUser(contact *sip.ContactHeader, fallback string) string {
	if contact != nil && contactUserPattern.MatchString(contact.Address.User) {
		return contact.Address.User
	}
	return fallback
}

func (e *Endpoint) allowedSource(req *sip.Request) (netip.AddrPort, bool) {
	peer, err := netip.ParseAddrPort(req.Source())
	return peer, err == nil && peer.Port() > 0 && e.allowed.Contains(peer.Addr())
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
	res.AppendHeader(sip.NewHeader("Allow", "REGISTER, OPTIONS, BYE"))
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
