package endpoint

import (
	"net/netip"
	"testing"

	"github.com/emiago/sipgo/sip"
)

func TestPublicMTLSRequiresPrivateLANAndAuthenticatedTLS(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"udp":                func(c *Config) { c.TLS = nil },
		"server-only":        func(c *Config) { c.TLS.DisableClientAuth = true },
		"implicit-listen-IP": func(c *Config) { c.TLS.ServerName = "" },
		"private-server-IP":  func(c *Config) { c.TLS.ServerName = "127.0.0.1" },
		"broad-lan":          func(c *Config) { c.Allowed = netip.MustParsePrefix("10.0.0.0/7") },
		"reserved-lan":       func(c *Config) { c.Allowed = netip.MustParsePrefix("100.64.0.0/10") },
	} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := sharedConfig(t)
			cfg.PublicMTLS = true
			cfg.TLS.ServerName = "sip.example.test"
			change(&cfg)
			if e, err := Start(t.Context(), cfg, nil); err == nil {
				e.Close()
				t.Fatal("unsafe public listener started")
			}
		})
	}
}

func TestPublicMTLSSourcePolicy(t *testing.T) {
	cfg, _ := sharedConfig(t)
	cfg.TLS.ServerName = "sip.example.test"
	cfg.Allowed = netip.MustParsePrefix("192.168.7.0/24")
	for _, enabled := range []bool{false, true} {
		cfg.PublicMTLS = enabled
		e, err := Start(t.Context(), cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer e.Close()
		req := sip.NewRequest(sip.REGISTER, sip.Uri{})
		for peer, want := range map[string]bool{
			"192.168.7.10:20001": true, "192.168.8.10:20001": false, "10.123.4.5:333": false,
			"100.120.12.1:555": false, "1.1.1.1:12345": enabled, "1.1.1.1:0": false, "invalid": false,
		} {
			req.SetSource(peer)
			if _, allowed := e.allowedSource(req); allowed != want {
				t.Errorf("public=%v peer=%s allowed=%v, want %v", enabled, peer, allowed, want)
			}
		}
	}
}
