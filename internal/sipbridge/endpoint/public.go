package endpoint

import (
	"errors"
	"net/netip"

	"vocat/internal/netguard"
)

// sourcePolicy applies identically at TCP accept and when validating SIP
// messages. A public client must still authenticate with mTLS and Digest.
type sourcePolicy struct {
	allowed    netip.Prefix
	publicMTLS bool
}

func (p sourcePolicy) allows(peer netip.AddrPort) bool {
	return peer.Port() != 0 && (p.allowed.Contains(peer.Addr()) ||
		p.publicMTLS && netguard.IsPublicIPv4(peer.Addr()))
}

func (cfg Config) sourcePolicy() (sourcePolicy, error) {
	if !cfg.Allowed.IsValid() || !cfg.Allowed.Addr().Is4() || cfg.Allowed.Bits() == 0 {
		return sourcePolicy{}, errors.New("SIP listener requires an allowed IPv4 prefix")
	}
	p := sourcePolicy{allowed: cfg.Allowed, publicMTLS: cfg.PublicMTLS}
	if !cfg.PublicMTLS {
		return p, nil
	}
	if cfg.TLS == nil || cfg.TLS.DisableClientAuth {
		return sourcePolicy{}, errors.New("public SIP requires mutual TLS")
	}
	ip, err := netip.ParseAddr(cfg.TLS.ServerName)
	if cfg.TLS.ServerName == "" || (err == nil && !netguard.IsPublicIPv4(ip)) {
		return sourcePolicy{}, errors.New("public SIP requires a TLS server name or public IPv4 address")
	}
	// The LAN exception must be wholly within a single private or loopback
	// range. A supernet could otherwise admit special-use addresses.
	for _, lan := range [...]netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("127.0.0.0/8"),
	} {
		if cfg.Allowed.Bits() >= lan.Bits() && lan.Contains(cfg.Allowed.Addr()) {
			return p, nil
		}
	}
	return sourcePolicy{}, errors.New("public SIP requires a private or loopback LAN prefix")
}
