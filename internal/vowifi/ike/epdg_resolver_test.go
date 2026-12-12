package ike

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestFilterValidPublicEPDGAddresses(t *testing.T) {
	for _, tc := range []struct {
		name string
		dns  []string
		want []string
	}{
		{
			name: "mixed answers preserve public ordering",
			dns: []string{
				"198.18.2.32", "192.0.2.28", "10.0.0.1", "172.16.0.1", "192.168.0.1",
				"127.0.0.1", "169.254.0.1", "224.0.0.1", "198.19.255.255", "203.0.113.30",
				"fc00::1", "fe80::1", "ff02::1", "0.0.0.0", "198.51.100.10", "2001:db8::1",
			},
			want: []string{"192.0.2.28", "203.0.113.30", "198.51.100.10", "2001:db8::1"},
		},
		{
			name: "only fake answers have no candidate",
			dns:  []string{"198.18.0.0", "::ffff:198.18.2.32", "198.19.255.255"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var addresses []net.IPAddr
			for _, value := range tc.dns {
				addresses = append(addresses, net.IPAddr{IP: net.ParseIP(value)})
			}
			var got []string
			for _, address := range filterValidPublicEPDGAddresses(addresses) {
				got = append(got, address.IP.String())
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("usable ePDG addresses = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestResolveEPDGWithECS(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("name"); got != "epdg.epc.mnc002.mcc262.pub.3gppnetwork.org" {
			t.Errorf("name = %q", got)
		}
		if got := r.URL.Query().Get("edns_client_subnet"); got != "109.192.0.0/24" {
			t.Errorf("edns_client_subnet = %q", got)
		}
		w.Header().Set("Content-Type", "application/dns-json")
		_, _ = fmt.Fprint(w, `{
          "Status": 0,
          "Question": [{"name":"epdg.example.","type":1}],
          "Answer": [
            {"name":"epdg.example.","type":5,"TTL":60,"data":"gateway.example."},
            {"name":"gateway.example.","type":1,"TTL":60,"data":"198.18.2.32"},
            {"name":"gateway.example.","type":1,"TTL":60,"data":"139.7.117.168"},
            {"name":"gateway.example.","type":1,"TTL":60,"data":"192.168.1.2"},
            {"name":"gateway.example.","type":1,"TTL":60,"data":"139.7.117.169"},
            {"name":"gateway.example.","type":1,"TTL":60,"data":"139.7.117.168"}
          ]
        }`)
	}))
	defer server.Close()

	addresses, err := resolveEPDGWithECS(
		context.Background(),
		server.Client(),
		server.URL,
		"epdg.epc.mnc002.mcc262.pub.3gppnetwork.org",
		"109.192.0.0/24",
	)
	if err != nil {
		t.Fatalf("resolveEPDGWithECS: %v", err)
	}
	if len(addresses) != 2 || addresses[0].IP.String() != "139.7.117.168" || addresses[1].IP.String() != "139.7.117.169" {
		t.Fatalf("addresses = %#v", addresses)
	}
}

func TestResolveEPDGWithECSRejectsEmptyAnswer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"Status":0,"Answer":[{"type":5,"data":"gateway.example."}]}`)
	}))
	defer server.Close()
	if _, err := resolveEPDGWithECS(context.Background(), server.Client(), server.URL, "epdg.example", "192.0.2.0/24"); err == nil {
		t.Fatal("empty address answer was accepted")
	}
}

func TestResolveEPDGWithECSRejectsFakeIPOnly(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"Status":0,"Answer":[{"type":1,"data":"198.18.2.32"},{"type":1,"data":"198.19.0.1"}]}`)
	}))
	defer server.Close()
	addresses, err := resolveEPDGWithECS(context.Background(), server.Client(), server.URL, "epdg.example", "")
	if err == nil || len(addresses) != 0 {
		t.Fatalf("fake-only DNS response yielded %v, err=%v", addresses, err)
	}
}
