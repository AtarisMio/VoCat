package netguard

import (
	"context"
	"net/netip"
	"testing"
)

func TestValidatePublicURLRejectsUnsafeDestinations(t *testing.T) {
	tests := []string{
		"http://127.0.0.1/plugin.zip",
		"https://[::1]/plugin.zip",
		"https://169.254.169.254/latest/meta-data/",
		"https://[64:ff9b::7f00:1]/",
		"https://[2002:7f00:1::]/",
		"file:///etc/passwd",
		"https://user:secret@example.com/plugin.zip",
	}
	for _, raw := range tests {
		if _, err := ValidatePublicURL(context.Background(), raw, false); err == nil {
			t.Errorf("ValidatePublicURL(%q) accepted an unsafe destination", raw)
		}
	}
}

func TestValidatePublicURLCanRequireHTTPS(t *testing.T) {
	if _, err := ValidatePublicURL(context.Background(), "http://8.8.8.8/plugin.zip", true); err == nil {
		t.Fatal("HTTP destination was accepted while HTTPS was required")
	}
}

func TestPublicIPv4(t *testing.T) {
	for _, ip := range []string{"1.1.1.1", "100.63.255.255", "100.128.0.0", "172.32.0.1", "223.255.255.254"} {
		if !IsPublicIPv4(netip.MustParseAddr(ip)) {
			t.Errorf("rejected global IPv4 %s", ip)
		}
	}
	if IsPublicIPv4(netip.Addr{}) {
		t.Fatal("accepted invalid IP")
	}
	for _, ip := range []string{
		"0.0.0.0", "0.1.2.3", "10.1.2.3", "100.64.0.0", "100.127.255.255", "127.0.0.1", "169.254.1.1",
		"172.16.0.1", "172.31.255.255", "192.0.0.11", "192.0.2.1", "192.88.99.9", "192.168.1.1",
		"198.18.0.1", "198.19.255.255", "198.51.100.1", "203.0.113.1", "224.0.0.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "::ffff:1.1.1.1", "2606:4700:4700::1111",
	} {
		if IsPublicIPv4(netip.MustParseAddr(ip)) {
			t.Errorf("accepted non-public IPv4 %s", ip)
		}
	}
}
