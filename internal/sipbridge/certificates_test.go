package sipbridge

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"software.sslmate.com/src/go-pkcs12"

	"vocat/internal/sipbridge/clientcert"
	"vocat/internal/sipbridge/endpoint"
	"vocat/internal/store"
)

func testSIPServer(t *testing.T, name string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{
		Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, leaf, leaf, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: private}))
}

func TestSIPFirstSetupThroughClientIdentity(t *testing.T) {
	options := Options{SettingsStore: managedOptions(t).SettingsStore, WebSetup: true}
	b := openManagedBridge(t, options)
	if v := b.View(); !v.SetupAvailable || v.Configured || v.Running {
		t.Fatal("fresh installation opened SIP")
	}
	r := SetupRequest{ListenIP: "127.0.0.1", LAN: "127.0.0.1/32", ServerName: "sip.example.test", DeviceID: "modem", Port: int(freeAddress(t).Port()), Password: rand.Text(), Extension: "6001"}
	if _, err := b.Setup(r); !errors.Is(err, ErrSIPInvalid) {
		t.Fatal("accepted missing modem")
	}
	if err := options.SettingsStore.UpsertDevice(t.Context(), store.Device{ID: r.DeviceID, Name: "Modem"}); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*SetupRequest){
		func(r *SetupRequest) { r.ListenIP = "0.0.0.0" },
		func(r *SetupRequest) { r.LAN = "0.0.0.0/0" },
		func(r *SetupRequest) { r.LAN = "10.0.0.0/8" },
		func(r *SetupRequest) { r.ListenIP = "203.0.113.1"; r.LAN = "203.0.113.0/24" },
		func(r *SetupRequest) { r.ServerName = "invalid/name" },
		func(r *SetupRequest) { r.Port = 0 },
		func(r *SetupRequest) { r.Password = "" },
	} {
		bad := r
		change(&bad)
		if _, err := b.Setup(bad); err == nil {
			t.Fatal("accepted unsafe binding")
		}
	}
	configured, err := b.Setup(r)
	if err != nil || configured.Running || !configured.MTLS || !configured.SRTP || !configured.SetupAvailable || configured.TLSAvailable || configured.Enabled || b.DeviceID() != r.DeviceID {
		t.Fatalf("initialization: %v", err)
	}
	if _, err := b.Setup(r); !errors.Is(err, ErrSIPRevisionConflict) {
		t.Fatal("repeated initial setup overwrote binding")
	}
	enable := editView(configured)
	enable.Enabled = true
	if _, err := b.Apply(enable); !errors.Is(err, ErrSIPTLSInvalid) {
		t.Fatal("opened TLS without certificates")
	}
	ca, err := b.ApplyCertificate(CertificateUpdate{Revision: configured.Revision, Kind: "generate_ca"})
	if err != nil || ca.TLSAvailable || ca.Certificates == nil || !ca.Certificates.CanIssue || len(ca.Certificates.ClientRoots) != 1 {
		t.Fatalf("stage CA first: %v", err)
	}
	cert, key := testSIPServer(t, r.ServerName)
	state, err := b.ApplyCertificate(CertificateUpdate{Revision: ca.Revision, Kind: "server", CertificatePEM: cert, KeyPEM: key})
	if err != nil || !state.MTLSAvailable || !state.Certificates.CustomServer || !state.Certificates.CustomClientCA {
		t.Fatalf("stage server: %v", err)
	}
	edit := r
	edit.Password = ""
	edit.Revision = state.Revision
	edit.LAN = "127.0.0.0/24"
	state, err = b.Setup(edit)
	if err != nil || state.LAN != edit.LAN || !state.MTLSAvailable {
		t.Fatalf("correct binding: %v", err)
	}
	enable = editView(state)
	enable.Enabled = true
	live, err := b.Apply(enable)
	if err != nil || !live.Running {
		t.Fatalf("start: %v", err)
	}
	edit.Revision = live.Revision
	if _, err := b.Setup(edit); !errors.Is(err, ErrSIPRevisionConflict) {
		t.Fatal("changed a running binding")
	}
	if _, _, err := b.IssueClientCertificate(state.Revision, rand.Text()); !errors.Is(err, ErrSIPRevisionConflict) {
		t.Fatal("issued with stale settings")
	}
	if _, _, err := b.IssueClientCertificate(live.Revision, "short"); !errors.Is(err, ErrSIPInvalid) {
		t.Fatal("weak password")
	}
	password := rand.Text()
	p12, filename, err := b.IssueClientCertificate(live.Revision, password)
	if err != nil || filename != "YakPhone-6001-mTLS.p12" || b.View().Revision != live.Revision {
		t.Fatalf("issue: %v", err)
	}
	clientKey, clientLeaf, _, err := pkcs12.DecodeChain(p12, password)
	if err != nil || clientLeaf.Subject.CommonName != "YakPhone 6001" {
		t.Fatalf("decode: %v", err)
	}
	row, err := options.SettingsStore.AppSetting(t.Context(), webSettingsKey)
	if err != nil || !row.Sensitive || bytes.Contains(row.Value, []byte(r.Password)) || bytes.Contains(row.Value, []byte(password)) {
		t.Fatal("unsafe credential storage")
	}
	raw, err := json.Marshal(live)
	if err != nil || bytes.Contains(raw, []byte("PRIVATE KEY")) || bytes.Contains(raw, []byte(b.listener.current.Verifier)) {
		t.Fatal("private key or verifier in response")
	}
	b.listener.service.Close()
	restarted := openManagedBridge(t, options)
	v := restarted.View()
	if !v.Running || !v.MTLSAvailable || !v.Certificates.CanIssue || v.Certificates.ClientCAPEM != live.Certificates.ClientCAPEM {
		t.Fatal("restart lost SIP certificates")
	}
	trust := x509.NewCertPool()
	trust.AppendCertsFromPEM([]byte(cert))
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", restarted.listener.base.Listen.String(), &tls.Config{
		RootCAs: trust, ServerName: r.ServerName, MinVersion: tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{clientLeaf.Raw}, PrivateKey: clientKey}},
	})
	if err != nil {
		t.Fatalf("restored listener did not trust issued certificate: %v", err)
	}
	// TLS 1.3 may report a successful client handshake before the server has
	// verified the handset. A SIP reply confirms acceptance of the restored key.
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	const optionsRequest = "OPTIONS sips:%[1]s SIP/2.0\r\n" +
		"Via: SIP/2.0/TLS %[2]s;branch=z9hG4bK-mtls\r\n" +
		"From: <sip:test@%[1]s>;tag=mtls\r\nTo: <sips:%[1]s>\r\n" +
		"Call-ID: mtls-test\r\nCSeq: 1 OPTIONS\r\nMax-Forwards: 8\r\nContent-Length: 0\r\n\r\n"
	_, err = fmt.Fprintf(conn, optionsRequest, r.ServerName, conn.LocalAddr())
	if err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "SIP/2.0 200 ") {
		t.Fatalf("restored listener did not accept the issued identity: %q, %v", line, err)
	}
	for _, kind := range []string{"client_ca", "server"} {
		if _, err := restarted.ApplyCertificate(CertificateUpdate{Kind: kind, Revision: v.Revision, Restore: true}); !errors.Is(err, ErrSIPTLSInvalid) {
			t.Fatal("removed required certificate")
		}
	}
	if !restarted.View().Running || restarted.View().Revision != v.Revision {
		t.Fatal("invalid update interrupted listener")
	}
}

func TestSIPCertificateFilesAndOverrides(t *testing.T) {
	dir := t.TempDir()
	file := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	server, key := testSIPServer(t, "example.test")
	ca, signer, err := clientcert.GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	options := managedOptions(t)
	options.Endpoint.TLS = &endpoint.TLSConfig{ServerName: "example.test", CertFile: file("fullchain", server), KeyFile: file("key", key), ClientCAFile: file("ca", string(ca))}
	options.ClientCAKeyFile = file("issuer", string(signer))
	b := openManagedBridge(t, options)
	v := b.View()
	if !v.Running || !v.Certificates.CanIssue || v.Certificates.CustomClientCA || v.Certificates.CustomServer {
		t.Fatal("file defaults missing")
	}
	if _, _, err := b.IssueClientCertificate(v.Revision, rand.Text()); err != nil {
		t.Fatal(err)
	}
	otherCA, otherKey, err := clientcert.GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	otherServer, otherServerKey := testSIPServer(t, "example.test")
	wrongServer, wrongKey := testSIPServer(t, "invalid.test")
	for _, bad := range []CertificateUpdate{
		{Kind: "server", CertificatePEM: server, KeyPEM: otherServerKey},
		{Kind: "server", CertificatePEM: wrongServer, KeyPEM: wrongKey},
		{Kind: "client_ca", CertificatePEM: string(ca), KeyPEM: string(otherKey)},
		{Kind: "client_ca", CertificatePEM: string(otherCA) + string(otherKey)},
		{Kind: "client_ca", CertificatePEM: server},
		{Kind: "client_ca", Restore: true, CertificatePEM: string(otherCA)},
		{Kind: "server", Restore: true, KeyPEM: key},
		{Kind: "generate_ca", Restore: true},
		{Kind: "server", CertificatePEM: strings.Repeat("A", 256<<10+1)},
		{Kind: "unknown"},
	} {
		bad.Revision = v.Revision
		if _, err := b.ApplyCertificate(bad); err == nil || b.View().Revision != v.Revision || !b.View().Running {
			t.Fatal("unsafe update changed listener")
		}
	}
	update := CertificateUpdate{Kind: "client_ca", Revision: v.Revision, CertificatePEM: string(otherCA)}
	release, ok := b.ClaimMedia(options.DeviceID, "call")
	if !ok {
		t.Fatal("claim failed")
	}
	if _, err := b.ApplyCertificate(update); !errors.Is(err, ErrSIPBusy) {
		t.Fatal("replaced CA during call")
	}
	release()
	v, err = b.ApplyCertificate(update)
	if err != nil || v.Certificates.CanIssue || !v.Certificates.CustomClientCA || v.Certificates.CustomServer {
		t.Fatalf("trust-only CA: %v", err)
	}
	if _, _, err := b.IssueClientCertificate(v.Revision, rand.Text()); !errors.Is(err, ErrSIPIssuerUnavailable) {
		t.Fatal("used external signer after CA override")
	}
	update.Revision, update.KeyPEM = v.Revision, string(otherKey)
	v, err = b.ApplyCertificate(update)
	if err != nil || !v.Certificates.CanIssue {
		t.Fatalf("issuer import: %v", err)
	}
	v, err = b.ApplyCertificate(CertificateUpdate{Kind: "server", CertificatePEM: otherServer, KeyPEM: otherServerKey, Revision: v.Revision})
	if err != nil || !v.Certificates.CustomServer || !v.Certificates.CustomClientCA {
		t.Fatalf("server override: %v", err)
	}
	for _, kind := range []string{"server", "client_ca"} {
		v, err = b.ApplyCertificate(CertificateUpdate{Kind: kind, Restore: true, Revision: v.Revision})
		if err != nil {
			t.Fatal(err)
		}
	}
	if v.Certificates.CustomServer || v.Certificates.CustomClientCA || v.Certificates.ClientCAPEM != string(ca) || !v.Certificates.CanIssue || !v.Running {
		t.Fatal("failed to restore defaults")
	}
	row, err := options.SettingsStore.AppSetting(t.Context(), b.listener.key)
	if err != nil || bytes.Contains(row.Value, []byte("PRIVATE KEY")) {
		t.Fatal("deployment keys persisted in settings")
	}
}
