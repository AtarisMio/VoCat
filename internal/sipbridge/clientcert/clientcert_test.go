package clientcert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"software.sslmate.com/src/go-pkcs12"
)

func testCA(t *testing.T) ([]byte, []byte, *x509.Certificate) {
	t.Helper()
	caPEM, keyPEM, err := GenerateCA()
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(caPEM)
	ca, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return caPEM, keyPEM, ca
}

func TestGenerateCAAndIssue(t *testing.T) {
	caPEM, keyPEM, ca := testCA(t)
	if !CanIssuePEM(caPEM, keyPEM) || ca.CheckSignatureFrom(ca) != nil ||
		!ca.IsCA || !ca.MaxPathLenZero || ca.MaxPathLen != 0 ||
		!ca.NotAfter.Equal(ca.NotBefore.AddDate(5, 0, 0)) ||
		ca.KeyUsage != x509.KeyUsageCertSign|x509.KeyUsageCRLSign ||
		!slices.Equal(ca.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) {
		t.Fatal("generated CA is invalid or not restricted to SIP clients")
	}
	caKey, ok := ca.PublicKey.(*ecdsa.PublicKey)
	if !ok || caKey.Curve != elliptic.P256() {
		t.Fatal("expected a P-256 CA")
	}

	otherCA, _, _ := testCA(t)
	bundle := bytes.Join([][]byte{otherCA, caPEM}, nil)
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	var previous *x509.Certificate
	for _, password := range []string{"测试密码", strings.Repeat("x", 128)} {
		pfx, err := IssuePEM(bundle, keyPEM, "6001", password)
		if err != nil {
			t.Fatal(err)
		}
		// Both the certificate safe and the shrouded private key use PBES2.
		pbes2 := []byte{0x06, 0x09, 0x2a, 0x86, 0x48, 0x86, 0xf7, 0x0d, 0x01, 0x05, 0x0d}
		if bytes.Count(pfx, pbes2) != 2 || bytes.Contains(pfx, ca.Raw) {
			t.Fatal("expected a PBES2-encrypted key and certificate chain")
		}
		if _, _, _, err := pkcs12.DecodeChain(pfx, "wrong"); err == nil {
			t.Fatal("wrong password accepted")
		}
		privateKey, leaf, chain, err := pkcs12.DecodeChain(pfx, password)
		if err != nil {
			t.Fatal(err)
		}
		key, ok := privateKey.(*ecdsa.PrivateKey)
		if !ok || key.Curve != elliptic.P256() || !key.PublicKey.Equal(leaf.PublicKey) || key.PublicKey.Equal(caKey) {
			t.Fatal("expected a distinct P-256 key matching the leaf")
		}
		if len(chain) != 1 || !chain[0].Equal(ca) {
			t.Fatal("expected only the matching issuer")
		}
		if leaf.Subject.CommonName != "YakPhone 6001" || leaf.IsCA || !leaf.BasicConstraintsValid ||
			leaf.KeyUsage != x509.KeyUsageDigitalSignature || leaf.NotAfter.Sub(leaf.NotBefore) != 365*24*time.Hour ||
			!slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}) {
			t.Fatal("unexpected client certificate constraints")
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
			t.Fatal(err)
		}
		if previous != nil && (previous.SerialNumber.Cmp(leaf.SerialNumber) == 0 || key.PublicKey.Equal(previous.PublicKey)) {
			t.Fatal("issuance reused a serial number or key")
		}
		previous = leaf
	}
}

func TestIssuerConstraints(t *testing.T) {
	_, keyPEM, ca := testCA(t)
	block, _ := pem.Decode(keyPEM)
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	resign := func(cert x509.Certificate) []byte {
		t.Helper()
		der, err := x509.CreateCertificate(rand.Reader, &cert, &cert, cert.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
	const password = "unit-test-password"
	ca.NotAfter = ca.NotBefore.Add(time.Hour)
	pfx, err := IssuePEM(resign(*ca), keyPEM, "6001", password)
	if err != nil {
		t.Fatal(err)
	}
	_, leaf, _, err := pkcs12.DecodeChain(pfx, password)
	if err != nil || !leaf.NotAfter.Equal(ca.NotAfter) {
		t.Fatal("leaf validity was not bounded by CA expiration")
	}
	for name, alter := range map[string]func(*x509.Certificate){
		"expired": func(c *x509.Certificate) {
			c.NotBefore = ca.NotBefore.Add(-2 * time.Hour)
			c.NotAfter = ca.NotBefore.Add(-time.Hour)
		},
		"future":      func(c *x509.Certificate) { c.NotBefore = ca.NotBefore.Add(30 * time.Minute) },
		"not a CA":    func(c *x509.Certificate) { c.IsCA, c.MaxPathLenZero = false, false },
		"not signing": func(c *x509.Certificate) { c.KeyUsage = x509.KeyUsageDigitalSignature },
		"server only": func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth} },
	} {
		t.Run(name, func(t *testing.T) {
			cert := *ca
			alter(&cert)
			certPEM := resign(cert)
			if CanIssuePEM(certPEM, keyPEM) {
				t.Fatal("invalid issuer accepted")
			}
			if pfx, err := IssuePEM(certPEM, keyPEM, "6001", password); err == nil || pfx != nil {
				t.Fatal("issued with an invalid issuer")
			}
		})
	}
}

func TestRejectUnrelatedPEMContent(t *testing.T) {
	ca, key, _ := testCA(t)
	_, otherKey, _ := testCA(t)
	join := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	for _, extra := range [][]byte{[]byte("garbage\n"), []byte("-----BEGIN PRIVATE KEY-----\nbroken\n"), otherKey, ca} {
		if CanIssuePEM(ca, join(key, extra)) || CanIssuePEM(ca, join(extra, key)) {
			t.Fatal("accepted extra material in signing key")
		}
	}
	for _, extra := range [][]byte{[]byte("garbage\n"), []byte("-----BEGIN CERTIFICATE-----\nbroken\n"), key} {
		if CanIssuePEM(join(ca, extra), key) || CanIssuePEM(join(extra, ca), key) {
			t.Fatal("accepted extra material in trust bundle")
		}
	}
	block, _ := pem.Decode(key)
	block.Headers = map[string]string{"Comment": "extra data"}
	if CanIssuePEM(ca, pem.EncodeToMemory(block)) {
		t.Fatal("accepted unrelated PEM headers")
	}
	if !CanIssuePEM(join([]byte(" \r\n"), ca), join(key, []byte(" \r\n"))) {
		t.Fatal("rejected surrounding whitespace")
	}
}

func TestInvalidInput(t *testing.T) {
	ca, key, _ := testCA(t)
	_, otherKey, _ := testCA(t)
	const password = "unit-test-password"
	for _, pair := range [][2][]byte{{nil, key}, {ca, nil}, {ca, otherKey}, {ca, ca}, {key, key}} {
		if CanIssuePEM(pair[0], pair[1]) {
			t.Fatal("bad or mismatched CA accepted")
		}
		if pfx, err := IssuePEM(pair[0], pair[1], "6001", password); err == nil || pfx != nil {
			t.Fatal("issued with a bad or mismatched CA")
		}
	}
	if CanIssue(ca, "") {
		t.Fatal("empty key path accepted")
	}
	if pfx, err := Issue(ca, "", "6001", password); err == nil || pfx != nil {
		t.Fatal("issued without a mounted key")
	}
	for _, extension := range []string{"", "600A", " 6001", "6001\n", "６００１", strings.Repeat("1", 17)} {
		if pfx, err := IssuePEM(ca, key, extension, password); err == nil || pfx != nil {
			t.Fatal("invalid extension accepted")
		}
	}
	for _, invalid := range []string{"", strings.Repeat("x", 11), strings.Repeat("x", 129), strings.Repeat("字", 43),
		password + "\x00", password + "\n", password + "\r", password + "\xff", password + "🔐"} {
		if pfx, err := IssuePEM(ca, key, "6001", invalid); !errors.Is(err, ErrInvalidPassword) || pfx != nil {
			t.Fatal("invalid password accepted")
		}
	}
}
