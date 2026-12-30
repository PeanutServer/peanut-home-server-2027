package p12

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// testIdentity makes a self-signed P-256 key + certificate for tests.
func testIdentity(t *testing.T) (*ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "test-nut"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatalf("parse certificate: %v", err)
	}
	return key, cert
}

// --- minimal DER walker for hermetic structural checks -------------------

func tlv(data []byte) (tag byte, content []byte, total int) {
	if len(data) < 2 {
		return 0, nil, 0
	}
	tag = data[0]
	l := int(data[1])
	hl := 2
	if l&0x80 != 0 {
		n := l & 0x7f
		l = 0
		for i := 0; i < n; i++ {
			l = l<<8 | int(data[2+i])
		}
		hl = 2 + n
	}
	if hl+l > len(data) {
		return tag, data[hl:], len(data)
	}
	return tag, data[hl : hl+l], hl + l
}

func children(content []byte) [][]byte {
	var out [][]byte
	for len(content) > 0 {
		_, _, total := tlv(content)
		if total == 0 {
			break
		}
		out = append(out, content[:total])
		content = content[total:]
	}
	return out
}

func val(b []byte) []byte {
	_, content, _ := tlv(b)
	return content
}

func oidString(b []byte) string {
	content := val(b)
	if len(content) == 0 {
		return "?"
	}
	parts := []string{strconv.Itoa(int(content[0] / 40)), strconv.Itoa(int(content[0] % 40))}
	v := 0
	for _, x := range content[1:] {
		v = (v << 7) | int(x&0x7f)
		if x&0x80 == 0 {
			parts = append(parts, strconv.Itoa(v))
			v = 0
		}
	}
	return strings.Join(parts, ".")
}

// parsePFX unwraps the top-level PFX SEQUENCE into version, authSafe octets,
// and the macData element.
func parsePFX(t *testing.T, der []byte) (version int, authSafe []byte, macData []byte) {
	t.Helper()
	if der[0] != 0x30 {
		t.Fatalf("PFX is not a SEQUENCE (tag %#x)", der[0])
	}
	_, content, _ := tlv(der)
	kids := children(content)
	if len(kids) != 3 {
		t.Fatalf("PFX has %d children, want 3", len(kids))
	}
	version = int(val(kids[0])[0])
	// authSafe ContentInfo: SEQUENCE { OID data, [0] { OCTET STRING <authSafe> } }
	_, ciContent, _ := tlv(kids[1])
	ciKids := children(ciContent)
	if len(ciKids) != 2 {
		t.Fatalf("authSafe ContentInfo has %d children, want 2", len(ciKids))
	}
	_, authSafe, _ = tlv(val(ciKids[1])) // OCTET STRING content = AuthSafe SEQUENCE TLV
	macData = kids[2]
	return version, authSafe, macData
}

func TestEncodeStructure(t *testing.T) {
	key, cert := testIdentity(t)
	der, err := Encode(key, cert, "testpw", Options{FriendlyName: "test-nut"})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}

	version, authSafe, macData := parsePFX(t, der)
	if version != 3 {
		t.Fatalf("version = %d, want 3", version)
	}

	// authSafe is the AuthSafe SEQUENCE TLV; it must hold exactly two ContentInfos.
	cis := children(val(authSafe))
	if len(cis) != 2 {
		t.Fatalf("AuthenticatedSafe has %d ContentInfos, want 2", len(cis))
	}
	// CI0 = encryptedData (cert bags), CI1 = data (key bag).
	_, c0, _ := tlv(cis[0])
	if got := oidString(children(c0)[0]); got != "1.2.840.113549.1.7.6" {
		t.Fatalf("CI0 OID = %s, want encryptedData 1.2.840.113549.1.7.6", got)
	}
	_, c1, _ := tlv(cis[1])
	if got := oidString(children(c1)[0]); got != "1.2.840.113549.1.7.1" {
		t.Fatalf("CI1 OID = %s, want data 1.2.840.113549.1.7.1", got)
	}

	// The key bag rides in CI1's plaintext SafeList. Unwrap:
	// [0] -> OCTET STRING -> SafeList SEQUENCE -> SafeBag { shroudedKeyBag, [0], attrs }.
	c1Kids := children(c1)
	_, safeListSeq, _ := tlv(val(c1Kids[1])) // OCTET STRING content = SafeList SEQUENCE TLV
	bags := children(val(safeListSeq))
	if len(bags) != 1 {
		t.Fatalf("key SafeList has %d bags, want 1", len(bags))
	}
	bagKids := children(val(bags[0]))
	if got := oidString(bagKids[0]); got != "1.2.840.113549.1.12.10.1.2" {
		t.Fatalf("bag OID = %s, want shroudedKeyBag 1.2.840.113549.1.12.10.1.2", got)
	}
	// bagAttributes is the third element: SET OF Attribute; find localKeyID.
	attrs := children(val(bagKids[2]))
	var foundLocalKeyID bool
	for _, attr := range attrs {
		attrKids := children(val(attr))
		if oidString(attrKids[0]) == "1.2.840.113549.1.9.21" { // localKeyID
			idVal := val(children(val(attrKids[1]))[0]) // first value
			want := sha1.Sum(cert.Raw)
			if !bytes.Equal(idVal, want[:]) {
				t.Fatalf("localKeyID = %x, want SHA-1(cert) %x", idVal, want)
			}
			foundLocalKeyID = true
		}
		if oidString(attrKids[0]) == "1.2.840.113549.1.9.20" { // friendlyName
			fnBytes := val(children(val(attrKids[1]))[0]) // BMPString content = UTF-16BE
			u16 := make([]uint16, 0, len(fnBytes)/2)
			for i := 0; i+1 < len(fnBytes); i += 2 {
				u16 = append(u16, binary.BigEndian.Uint16(fnBytes[i:i+2]))
			}
			if fn := string(utf16.Decode(u16)); fn != "test-nut" {
				t.Fatalf("friendlyName = %q, want %q", fn, "test-nut")
			}
		}
	}
	if !foundLocalKeyID {
		t.Fatal("no localKeyID attribute on the key bag")
	}

	// macData: DigestInfo { algId, digest }, salt, iterations.
	macKids := children(val(macData))
	if len(macKids) != 3 {
		t.Fatalf("macData has %d children, want 3", len(macKids))
	}
}

func TestEncodeErrors(t *testing.T) {
	key, cert := testIdentity(t)
	if _, err := Encode(nil, cert, "pw", Options{}); err == nil {
		t.Fatal("Encode(nil key) succeeded, want error")
	}
	if _, err := Encode(key, nil, "pw", Options{}); err == nil {
		t.Fatal("Encode(nil cert) succeeded, want error")
	}
}

func haveOpenSSL(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("openssl not available")
	}
	return p
}

func TestOpenSSLAcceptance(t *testing.T) {
	haveOpenSSL(t)
	key, cert := testIdentity(t)
	der, err := Encode(key, cert, "pairing-code", Options{FriendlyName: "test-nut"})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "out.p12")
	if err := os.WriteFile(path, der, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("openssl", "pkcs12", "-info", "-in", path, "-passin", "pass:pairing-code", "-noout")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("openssl pkcs12 -info failed: %v\n%s", err, out)
	}
}

func TestOpenSSLRoundTrip(t *testing.T) {
	haveOpenSSL(t)
	key, cert := testIdentity(t)
	der, err := Encode(key, cert, "pairing-code", Options{FriendlyName: "test-nut"})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "out.p12")
	if err := os.WriteFile(path, der, 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.pem")
	cmd := exec.Command("openssl", "pkcs12", "-in", path, "-nodes", "-passin", "pass:pairing-code", "-out", out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("openssl pkcs12 extract: %v\n%s", err, b)
	}
	pemBytes, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var gotCert *x509.Certificate
	var gotKey *ecdsa.PrivateKey
	for {
		var block *pem.Block
		block, pemBytes = pem.Decode(pemBytes)
		if block == nil {
			break
		}
		switch block.Type {
		case "CERTIFICATE":
			c, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				t.Fatalf("parse extracted cert: %v", err)
			}
			gotCert = c
		case "PRIVATE KEY", "EC PRIVATE KEY":
			var k interface{}
			if block.Type == "PRIVATE KEY" {
				k, err = x509.ParsePKCS8PrivateKey(block.Bytes)
			} else {
				k, err = x509.ParseECPrivateKey(block.Bytes)
			}
			if err != nil {
				t.Fatalf("parse extracted key: %v", err)
			}
			ec, ok := k.(*ecdsa.PrivateKey)
			if !ok {
				t.Fatalf("extracted key is %T, want *ecdsa.PrivateKey", k)
			}
			gotKey = ec
		}
	}
	if gotCert == nil {
		t.Fatal("no certificate extracted by openssl")
	}
	if !gotCert.Equal(cert) {
		t.Fatal("extracted certificate does not match the input")
	}
	if gotKey == nil {
		t.Fatal("no key extracted by openssl")
	}
	// Equal takes a crypto.PublicKey holding *ecdsa.PublicKey, so pass a pointer.
	if !gotKey.PublicKey.Equal(&key.PublicKey) {
		gk, ik := gotKey.PublicKey, key.PublicKey
		t.Fatalf("extracted key does not match the input:\n got X=%x Y=%x\nwant X=%x Y=%x",
			gk.X, gk.Y, ik.X, ik.Y)
	}
}

func TestOpenSSLTamper(t *testing.T) {
	haveOpenSSL(t)
	key, cert := testIdentity(t)
	der, err := Encode(key, cert, "pairing-code", Options{})
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "out.p12")
	tampered := append([]byte{}, der...)
	// Flip a bit inside the opaque encrypted ciphertext so the ASN.1 stays
	// valid but the MAC no longer matches.
	tampered[len(tampered)/2] ^= 0x01
	if err := os.WriteFile(path, tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("openssl", "pkcs12", "-info", "-in", path, "-passin", "pass:pairing-code", "-noout")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("tampered archive was accepted by openssl:\n%s", out)
	}
	t.Logf("openssl rejected the tampered archive:\n%s", out)
}
