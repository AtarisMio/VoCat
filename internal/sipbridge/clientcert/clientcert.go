// Package clientcert issues SIP mTLS identities for YakPhone.
package clientcert

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"software.sslmate.com/src/go-pkcs12"
)

// ErrInvalidPassword indicates a password that cannot protect the PKCS#12 file.
var ErrInvalidPassword = errors.New("invalid PKCS#12 password")

// GenerateCA creates a dedicated five-year SIP client CA. The caller is
// responsible for keeping the returned PKCS#8 private key confidential.
func GenerateCA() (caPEM, keyPEM []byte, err error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, errors.New("could not generate SIP client CA key")
	}
	now := time.Now().UTC().Truncate(time.Second)
	ca := &x509.Certificate{
		Subject:               pkix.Name{CommonName: "VoCat SIP Client CA"},
		NotBefore:             now,
		NotAfter:              now.AddDate(5, 0, 0),
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, &key.PublicKey, key)
	if err != nil {
		return nil, nil, errors.New("could not sign SIP client CA")
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, nil, errors.New("could not encode SIP client CA key")
	}
	defer clear(keyDER)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), nil
}

// CanIssue reports whether the mounted private key matches a usable issuer in
// the current SIP client trust bundle. It never generates a handset key.
func CanIssue(caPEM []byte, keyPath string) bool {
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return false
	}
	defer clear(keyPEM)
	return CanIssuePEM(caPEM, keyPEM)
}

// CanIssuePEM checks an in-memory issuer without writing either PEM to disk.
func CanIssuePEM(caPEM, keyPEM []byte) bool {
	return loadIssuer(caPEM, keyPEM, time.Now()) != nil
}

// pem.Decode normally skips garbage and malformed blocks. Reject them here
// so an imported issuer cannot smuggle extra data into persisted settings.
func nextPEM(data []byte) (*pem.Block, []byte) {
	data = bytes.TrimSpace(data)
	begin := []byte("-----BEGIN ")
	block, rest := pem.Decode(data)
	if block == nil || len(block.Headers) != 0 || !bytes.HasPrefix(data, begin) || bytes.Count(data[:len(data)-len(rest)], begin) != 1 {
		return nil, nil
	}
	return block, bytes.TrimSpace(rest)
}

func loadIssuer(caPEM, keyPEM []byte, now time.Time) *tls.Certificate {
	key, rest := nextPEM(keyPEM)
	if key == nil {
		return nil
	}
	defer clear(key.Bytes)
	if len(rest) != 0 || (key.Type != "PRIVATE KEY" && key.Type != "EC PRIVATE KEY" && key.Type != "RSA PRIVATE KEY") {
		return nil
	}

	var issuer *tls.Certificate
	for len(caPEM) > 0 {
		block, rest := nextPEM(caPEM)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil
		}
		caPEM = rest
		ca, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !ca.IsCA || ca.KeyUsage != 0 && ca.KeyUsage&x509.KeyUsageCertSign == 0 {
			return nil
		}
		if issuer != nil || now.Before(ca.NotBefore) || !now.Before(ca.NotAfter) || len(ca.UnhandledCriticalExtensions) > 0 {
			continue
		}
		if len(ca.ExtKeyUsage)+len(ca.UnknownExtKeyUsage) > 0 &&
			!slices.Contains(ca.ExtKeyUsage, x509.ExtKeyUsageAny) &&
			!slices.Contains(ca.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
			continue
		}
		// A trust bundle can include old roots during a CA rotation. Include
		// only the matching issuer in the exported client identity.
		pair, err := tls.X509KeyPair(pem.EncodeToMemory(block), keyPEM)
		if err == nil {
			pair.Leaf = ca
			issuer = &pair
		}
	}
	return issuer
}

// Issue returns a new password-protected PKCS#12 identity. Only the client
// private key and the public leaf and issuer certificates enter the archive.
func Issue(caPEM []byte, keyPath, extension, password string) ([]byte, error) {
	keyPEM, err := os.ReadFile(keyPath)
	if err != nil {
		return nil, errors.New("SIP client certificate issuer unavailable")
	}
	defer clear(keyPEM)
	return IssuePEM(caPEM, keyPEM, extension, password)
}

// IssuePEM is the in-memory equivalent of Issue for a built-in SIP client CA.
func IssuePEM(caPEM, keyPEM []byte, extension, password string) ([]byte, error) {
	if len(extension) == 0 || len(extension) > 16 || strings.Trim(extension, "0123456789") != "" {
		return nil, errors.New("invalid SIP extension")
	}
	// PKCS#12 encodes the MAC password as a null-terminated BMPString.
	if len(password) < 12 || len(password) > 128 || !utf8.ValidString(password) ||
		strings.ContainsAny(password, "\r\n\x00") || strings.IndexFunc(password, func(r rune) bool { return r > 0xffff }) >= 0 {
		return nil, ErrInvalidPassword
	}
	now := time.Now().UTC().Truncate(time.Second)
	issuer := loadIssuer(caPEM, keyPEM, now)
	if issuer == nil {
		return nil, errors.New("SIP client certificate issuer unavailable")
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, errors.New("could not generate SIP client key")
	}
	expires := now.Add(365 * 24 * time.Hour)
	if issuer.Leaf.NotAfter.Before(expires) {
		expires = issuer.Leaf.NotAfter
	}
	template := &x509.Certificate{
		// A nil serial number requests a cryptographically random serial.
		Subject:               pkix.Name{CommonName: "YakPhone " + extension},
		NotBefore:             now,
		NotAfter:              expires,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, issuer.Leaf, &key.PublicKey, issuer.PrivateKey)
	if err != nil {
		return nil, errors.New("could not sign SIP client certificate")
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, errors.New("could not parse SIP client certificate")
	}
	pfx, err := pkcs12.Modern2023.WithIterations(100_000).Encode(key, leaf, []*x509.Certificate{issuer.Leaf}, password)
	if err != nil {
		return nil, errors.New("could not encode SIP client identity")
	}
	return pfx, nil
}
