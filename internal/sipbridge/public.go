package sipbridge

import (
	"errors"
	"net"
	"net/netip"
	"regexp"

	"vocat/internal/netguard"
	"vocat/internal/sipbridge/media"
)

var publicInterfaceName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,14}$`)

// A snapshot for a single call, including the port last applied through the
// web UI. Resolve the interface again on every call after PPP reconnects.
type mediaRoute struct {
	listen          netip.AddrPort
	publicInterface string
	secure          bool
	deferPublicBind bool
}

func (l *listenerSettings) mediaRoute() mediaRoute {
	return mediaRoute{
		listen:          netip.AddrPortFrom(l.base.Listen.Addr(), uint16(l.current.Port)),
		publicInterface: l.publicInterface,
		secure:          l.current.SRTP,
	}
}

func (r mediaRoute) open(peer netip.Addr) (*media.Session, error) {
	return r.openWith(peer, interfaceIPv4)
}

func (r mediaRoute) openWith(peer netip.Addr, address func(string) (netip.Addr, error)) (*media.Session, error) {
	if peer.IsPrivate() || peer.IsLoopback() {
		if r.secure {
			return media.OpenSecure(r.listen.Addr(), peer)
		}
		return media.Open(r.listen.Addr(), peer)
	}
	if !r.secure || r.publicInterface == "" || !netguard.IsPublicIPv4(peer) {
		return nil, errors.New("SIP peer is outside the permitted media networks")
	}
	ip, err := address(r.publicInterface)
	if err != nil {
		return nil, err
	}
	if r.deferPublicBind {
		return media.PreparePublicSecure(r.listen.Addr(), peer, ip, r.listen.Port())
	}
	return media.OpenPublicSecure(r.listen.Addr(), peer, ip, r.listen.Port())
}

func interfaceIPv4(name string) (netip.Addr, error) {
	iface, err := net.InterfaceByName(name)
	if err != nil || iface.Flags&net.FlagUp == 0 {
		return netip.Addr{}, errors.New("public SIP interface unavailable")
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return netip.Addr{}, err
	}
	var ip netip.Addr
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err != nil || !netguard.IsPublicIPv4(prefix.Addr()) {
			continue
		}
		if ip.IsValid() && ip != prefix.Addr() {
			return netip.Addr{}, errors.New("public SIP interface has multiple public IPv4 addresses")
		}
		ip = prefix.Addr()
	}
	if !ip.IsValid() {
		return netip.Addr{}, errors.New("public SIP interface has no public IPv4 address")
	}
	return ip, nil
}
