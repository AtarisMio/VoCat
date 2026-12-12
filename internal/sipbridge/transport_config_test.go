package sipbridge

import "testing"

func TestSIPTransportConfiguration(t *testing.T) {
	env := map[string]string{
		"VOCAT_SIP_LISTEN": "192.168.50.1:5061", "VOCAT_SIP_LAN": "192.168.50.0/24",
		"VOCAT_SIP_EXTENSION": "6001", "VOCAT_SIP_DEVICE": "ec20",
		"VOCAT_SIP_PASSWORD": "example-test-extension-secret",
	}
	getenv := func(key string) string { return env[key] }
	assertTransport := func(secure bool) {
		t.Helper()
		options, err := FromEnvironment(getenv)
		if err != nil || options == nil || (options.Endpoint.TLS != nil) != secure {
			t.Fatalf("configuration did not select expected secure=%t transport: %v", secure, err)
		}
	}
	assertTransport(false)
	env["VOCAT_SIP_TRANSPORT"] = "udp"
	assertTransport(false)
	env["VOCAT_SIP_TRANSPORT"] = "tls"
	if _, err := FromEnvironment(getenv); err == nil {
		t.Fatal("TLS transport accepted missing files")
	}
	env["VOCAT_SIP_TLS_CERT_FILE"] = "/etc/vocat/server.pem"
	env["VOCAT_SIP_TLS_KEY_FILE"] = "/etc/vocat/server.key"
	env["VOCAT_SIP_TLS_CLIENT_CA_FILE"] = "/etc/vocat/client-ca.pem"
	assertTransport(true)
	delete(env, "VOCAT_SIP_TRANSPORT")
	assertTransport(true)
	for _, transport := range []string{"udp", "tcp", "invalid"} {
		env["VOCAT_SIP_TRANSPORT"] = transport
		if _, err := FromEnvironment(getenv); err == nil {
			t.Fatalf("TLS settings accepted invalid or inconsistent transport %q", transport)
		}
	}
}
