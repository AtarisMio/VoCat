package sipbridge

import (
	"crypto/rand"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"testing"

	"vocat/internal/sipbridge/endpoint"
)

func TestPublicModeRequiresSecureTransport(t *testing.T) {
	env := map[string]string{
		"VOCAT_SIP_LISTEN": "192.168.50.1:5061", "VOCAT_SIP_LAN": "192.168.50.0/24",
		"VOCAT_SIP_EXTENSION": "1001", "VOCAT_SIP_DEVICE": "phone", "VOCAT_SIP_PASSWORD": rand.Text(),
		"VOCAT_SIP_PUBLIC_INTERFACE": "ppp0",
	}
	get := func(k string) string { return env[k] }
	listen := env["VOCAT_SIP_LISTEN"]
	delete(env, "VOCAT_SIP_LISTEN")
	if _, err := FromEnvironment(get); err == nil {
		t.Fatal("public interface silently ignored without configured listener")
	}
	env["VOCAT_SIP_LISTEN"] = listen
	if _, err := FromEnvironment(get); err == nil {
		t.Fatal("allowed public UDP")
	}
	env["VOCAT_SIP_TRANSPORT"] = "tls"
	env["VOCAT_SIP_TLS_CERT_FILE"] = "/example/cert.pem"
	env["VOCAT_SIP_TLS_KEY_FILE"] = "/example/server.key"
	env["VOCAT_SIP_TLS_CLIENT_CA_FILE"] = "/example/clients.pem"
	if _, err := FromEnvironment(get); err == nil {
		t.Fatal("missing public host")
	}
	env["VOCAT_SIP_TLS_SERVER_NAME"] = "sip.example.net"
	opt, err := FromEnvironment(get)
	if err != nil || opt.PublicInterface != "ppp0" {
		t.Fatal("invalid interface setting", err)
	}
	l := &listenerSettings{base: opt.Endpoint, publicInterface: opt.PublicInterface}
	verifier, err := opt.Endpoint.Verifier()
	if err != nil {
		t.Fatal(err)
	}
	l.base.Password = ""
	s := savedSettings{Port: 5061, Enabled: true, Extension: "1001", Transport: "tls", MTLS: true, SRTP: true, Verifier: verifier}
	cfg, err := l.config(s)
	if err != nil || !cfg.PublicMTLS {
		t.Fatal("not accepting public mTLS", err)
	}
	l.current = s
	b := Bridge{deviceID: "phone", listener: l}
	if !b.View().PublicMTLS {
		t.Fatal("public security not shown in UI")
	}
	other := cfg
	other.PublicMTLS = false
	if sameTransport(cfg, other) {
		t.Fatal("public and LAN listeners equated")
	}
	for _, change := range []func(*savedSettings){
		func(c *savedSettings) { c.SRTP = false }, func(c *savedSettings) { c.MTLS = false }, func(c *savedSettings) { c.Transport = "udp"; c.MTLS = false; c.SRTP = false },
	} {
		bad := s
		change(&bad)
		if _, err := l.config(bad); err == nil {
			t.Fatal("security downgrade allowed")
		}
	}
	for _, bad := range []string{"..", "wan/0", "not a link", "*"} {
		env["VOCAT_SIP_PUBLIC_INTERFACE"] = bad
		if _, err := FromEnvironment(get); err == nil {
			t.Fatal("bad interface name accepted")
		}
	}
}

func TestPublicMediaSelectsCurrentAddressAndActivePort(t *testing.T) {
	var local = netip.MustParseAddr("127.0.0.1")
	peer := netip.MustParseAddr("1.1.1.1")
	udp, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := udp.LocalAddr().(*net.UDPAddr).Port
	udp.Close()
	l := listenerSettings{base: endpoint.Config{Listen: netip.AddrPortFrom(local, 5061)}, publicInterface: "ppp0", current: savedSettings{Port: port, SRTP: true, MTLS: true, Transport: "tls"}}
	route := l.mediaRoute()
	var ip = netip.MustParseAddr("8.8.8.8")
	resolve := func(s string) (netip.Addr, error) {
		if s != "ppp0" {
			t.Fatal("wrong interface")
		}
		return ip, nil
	}
	for _, next := range []string{"8.8.8.8", "8.8.4.4"} {
		ip = netip.MustParseAddr(next)
		session, err := route.openWith(peer, resolve)
		if err != nil {
			t.Fatal(err)
		}
		sdp := string(session.Offer())
		session.Close()
		if !strings.Contains(sdp, "c=IN IP4 "+next) || strings.Contains(sdp, local.String()) || !strings.Contains(sdp, "m=audio "+strconv.Itoa(port)+" RTP/SAVP") {
			t.Fatal("wrong public media route")
		}
	}
	ip = netip.MustParseAddr("100.64.0.2")
	if _, err := route.openWith(peer, resolve); err == nil {
		t.Fatal("advertised a CGNAT address")
	}
	if _, err := route.openWith(netip.MustParseAddr("192.0.2.1"), resolve); err == nil {
		t.Fatal("accepted reserved peer")
	}
	lan, err := route.openWith(local, func(string) (netip.Addr, error) { t.Fatal("LAN depended on public route"); return netip.Addr{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	lan.Close()
	route.publicInterface = ""
	if _, err := route.openWith(peer, resolve); err == nil {
		t.Fatal("used a public destination in LAN mode")
	}
}
