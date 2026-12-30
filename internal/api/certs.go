package api

// D9 client-certificate issuance: the Shell CA (the self-signed
// ca.crt/ca.key EnsureCerts generates) signs two kinds of client certs:
// nuts (from an enroll CSR) and admin browsers (from the pairing flow).
//
// Cert lifetime is fork 2 of the D9 decision: LONG-LIVED (10 years).
// Rotation costs a re-pair, so certs outlive the convenience of renewing
// them. The CA itself has no expiry enforcement on this side — it is the
// trust anchor for VerifyClientCertIfGiven (Serve) and authNut's
// cert-first lookup.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"time"
)

// clientCertValidity is fork 2 of the D9 decision (long-lived certs).
const clientCertValidity = 10 * 365 * 24 * time.Hour

// casigner signs client certs with the Shell CA key.
type casigner struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
}

// loadCASigner reads the CA key + certificate from the certs dir.
// EnsureCerts writes the key as SEC1 ("EC PRIVATE KEY") PEM.
func loadCASigner(certsDir string) (*casigner, error) {
	keyPEM, err := os.ReadFile(filepath.Join(certsDir, "ca.key"))
	if err != nil {
		return nil, fmt.Errorf("read ca key: %w", err)
	}
	kb, _ := pem.Decode(keyPEM)
	if kb == nil {
		return nil, fmt.Errorf("ca key: no PEM block")
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse ca key: %w", err)
	}
	certPEM, err := os.ReadFile(filepath.Join(certsDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("read ca cert: %w", err)
	}
	cb, _ := pem.Decode(certPEM)
	if cb == nil {
		return nil, fmt.Errorf("ca cert: no PEM block")
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse ca cert: %w", err)
	}
	return &casigner{cert: cert, key: key}, nil
}

// issueClientCSR verifies a PKCS#10 CSR — self-signature intact and CN
// equal to the machine name — then signs it with the Shell CA for client
// auth. It returns the cert DER and its fingerprint (hex sha256 of the
// DER, the machines.cert_fp form).
func (ca *casigner) issueClientCSR(name string, csrDER []byte) (certDER []byte, fp string, err error) {
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, "", fmt.Errorf("parse csr: %w", err)
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, "", fmt.Errorf("csr self-signature: %w", err)
	}
	if csr.Subject.CommonName != name || name == "" {
		return nil, "", fmt.Errorf("csr name %q does not match machine %q", csr.Subject.CommonName, name)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serialNumber(),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(clientCertValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, csr.PublicKey, ca.key)
	if err != nil {
		return nil, "", fmt.Errorf("sign csr: %w", err)
	}
	return der, certFingerprint(der), nil
}

// issueClientCert generates a fresh P-256 key and signs its client-auth
// cert for cn (the admin-browser pairing flow).
func (ca *casigner) issueClientCert(cn string) (key *ecdsa.PrivateKey, cert *x509.Certificate, err error) {
	key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate key: %w", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serialNumber(),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(clientCertValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, key.Public(), ca.key)
	if err != nil {
		return nil, nil, fmt.Errorf("sign cert: %w", err)
	}
	cert, err = x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, fmt.Errorf("parse issued cert: %w", err)
	}
	return key, cert, nil
}

// certFingerprint is hex(sha256(DER)) — the machines.cert_fp form and
// the authNut cert-first lookup key.
func certFingerprint(certDER []byte) string {
	sum := sha256.Sum256(certDER)
	return hex.EncodeToString(sum[:])
}

// serialNumber is a random positive 128-bit serial (RFC 5280 §4.1.2.2).
func serialNumber() *big.Int {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err == nil {
		b[0] &= 0x7f // keep it positive
		return new(big.Int).SetBytes(b)
	}
	// crypto/rand does not fail in practice; this is only a belt-and-
	// braces fallback for the serial.
	return big.NewInt(time.Now().UnixNano())
}

// signer lazily loads the Shell CA, generating the certs if they are
// missing (the same idempotent EnsureCerts the TLS path uses). D9
// issues client certs through it: nuts (enroll CSRs) and admin
// browsers (the pairing flow).
func (s *Server) signer() (*casigner, error) {
	s.caMu.Lock()
	defer s.caMu.Unlock()
	if s.ca != nil {
		return s.ca, nil
	}
	if _, _, err := EnsureCerts(s.cfg); err != nil {
		return nil, err
	}
	ca, err := loadCASigner(s.cfg.CertsDir())
	if err != nil {
		return nil, err
	}
	s.ca = ca
	return ca, nil
}

// tlsConfig builds the server's TLS config: the Shell's own cert plus
// mTLS client-cert support (D9). ClientAuth is VerifyClientCertIfGiven:
// nuts present a client cert (verified against the Shell CA — a bad one
// aborts the handshake), an unpaired admin browser simply presents
// nothing, and the login cert gate turns that into a 428.
func (s *Server) tlsConfig() (certFile, keyFile string, cfg *tls.Config, err error) {
	certFile, keyFile, err = EnsureCerts(s.cfg)
	if err != nil {
		return "", "", nil, err
	}
	caPath := filepath.Join(s.cfg.CertsDir(), "ca.crt")
	caDER, err := os.ReadFile(caPath)
	if err != nil {
		return "", "", nil, fmt.Errorf("read ca cert: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caDER) {
		return "", "", nil, fmt.Errorf("no certs in %s", caPath)
	}
	return certFile, keyFile, &tls.Config{
		MinVersion: tls.VersionTLS12,
		ClientAuth: tls.VerifyClientCertIfGiven,
		ClientCAs:  pool,
	}, nil
}
