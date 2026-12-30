// Package p12 writes PKCS#12 (PFX) archives using only the Go standard
// library.
//
// It exists for DESIGN D9: at enroll time the shell issues each nut a client
// certificate and hands the nut a .p12 (private key + certificate) protected by
// the pairing code, so the nut can present it for mTLS. The writer reproduces
// the layout openssl 3.x emits by default -- PBES2 with PBKDF2-HMAC-SHA256 and
// AES-256-CBC, a SHA-256 MAC -- and was pinned against openssl-generated
// references with a hand-rolled ASN.1 probe (see the peanut-home-server skill's
// references/pkcs12.md).
//
// The output is DER and the contract is "openssl can read it", not "byte
// identical to openssl": random salts and IVs make two encodings of the same
// inputs differ. What must hold is the structure, the MAC, and the bag
// contents. Confirm any archive with `openssl pkcs12 -info`.
package p12

import (
	"bytes"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"errors"
	"fmt"
	"hash"
	"io"
	"sort"
)

// Object identifiers used in the archive. The values are byte-for-byte the ones
// openssl 3.x writes (references/pkcs12.md); a one-byte typo in an OID silently
// yields an archive openssl misreads.
var (
	oidData            = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 1}  // pkcs-7 data
	oidEncryptedData   = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 7, 6}  // pkcs-7 encryptedData
	oidPBES2           = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 13} // PBES2
	oidPBKDF2          = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 5, 12} // PBKDF2
	oidHMACSHA256      = asn1.ObjectIdentifier{1, 2, 840, 113549, 2, 9}     // hmacWithSHA256
	oidAES256CBC       = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 1, 42}
	oidSHA256          = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 2, 1}
	oidCertBag         = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 3}
	oidShroudedKeyBag  = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 12, 10, 1, 2}
	oidX509Certificate = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 22, 1}
	oidFriendlyName    = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 20}
	oidLocalKeyID      = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 21}
)

const (
	defaultIterations = 2048 // openssl 3.x default for the PBES2 bags and the MAC
	saltLen           = 16   // PBES2 salt
	ivLen             = 16   // AES block size
	macSaltLen        = 8    // macData salt (openssl writes 8)
	aesKeyLen         = 32   // AES-256
)

// Options tunes Encode. The zero value is valid and reproduces openssl's
// default export: PBES2/AES-256-CBC, a SHA-256 MAC, 2048 iterations, and a
// localKeyID attribute on both bags.
type Options struct {
	// Chain lists extra certificates (e.g. the issuing CA) emitted after the
	// leaf certificate, each as its own certificate bag. Chain bags carry no
	// friendlyName.
	Chain []*x509.Certificate
	// FriendlyName, when non-empty, is added as a friendlyName attribute
	// (BMPString) on the key bag and the leaf certificate bag, matching
	// `openssl pkcs12 -export -name X`.
	FriendlyName string
	// Iterations is the PBES2 and MAC iteration count. Zero selects 2048.
	Iterations int
}

// Encode packs a private key, its certificate, and optional chain certificates
// into a PKCS#12 (PFX) archive protected by password. The password is used raw
// for the PBES2 bags and BMP+NULL for the MAC, exactly as openssl does. The
// result is DER; confirm it with `openssl pkcs12 -info -in file -passin pass:PW`.
func Encode(key crypto.PrivateKey, cert *x509.Certificate, password string, opts Options) ([]byte, error) {
	if key == nil {
		return nil, errors.New("p12: nil private key")
	}
	if cert == nil {
		return nil, errors.New("p12: nil certificate")
	}
	iter := opts.Iterations
	if iter <= 0 {
		iter = defaultIterations
	}

	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("p12: marshal private key: %w", err)
	}

	// Key bag: the PKCS#8 key is shrouded with PBES2 inside the bag, so its
	// outer ContentInfo is plaintext -- openssl's default split.
	keyBag, err := buildKeyBag(keyDER, password, iter, cert.Raw, opts.FriendlyName)
	if err != nil {
		return nil, err
	}
	ciKey := dataContentInfo(derSeq(keyBag))

	// Certificate bags: leaf first (with the friendlyName), then the chain.
	// They ride in an encryptedData ContentInfo, again matching openssl.
	certBags := make([][]byte, 0, 1+len(opts.Chain))
	leafBag, err := buildCertBag(cert.Raw, opts.FriendlyName)
	if err != nil {
		return nil, err
	}
	certBags = append(certBags, leafBag)
	for _, c := range opts.Chain {
		b, err := buildCertBag(c.Raw, "")
		if err != nil {
			return nil, err
		}
		certBags = append(certBags, b)
	}
	ciCert, err := encryptedContentInfo(derSeq(certBags...), password, iter)
	if err != nil {
		return nil, err
	}

	// AuthenticatedSafe is the SEQUENCE of the two ContentInfos. Its DER bytes
	// are exactly what the MAC covers: the octets of the authSafe OCTET STRING.
	authSafe := derSeq(ciCert, ciKey)
	macData, err := buildMacData(authSafe, password, iter)
	if err != nil {
		return nil, err
	}

	// PFX ::= SEQUENCE { version 3, authSafe ContentInfo, macData }.
	return derSeq(
		intTLV(3),
		derSeq(oidTLV(oidData), ctx0(octetString(authSafe))),
		macData,
	), nil
}

// buildKeyBag builds the pkcs8ShroudedKeyBag SafeBag. The PKCS#8 key DER is
// encrypted with PBES2 into an EncryptedPrivateKeyInfo -- there is NO version
// INTEGER here (that belongs to the PKCS#7 EncryptedData, not the key bag).
func buildKeyBag(keyDER []byte, password string, iter int, localKeyIDCert []byte, friendlyName string) ([]byte, error) {
	algID, ct, err := pbes2Encrypt(keyDER, password, iter)
	if err != nil {
		return nil, err
	}
	epi := derSeq(algID, octetString(ct)) // EncryptedPrivateKeyInfo
	lkid := sha1.Sum(localKeyIDCert)
	return derSeq(
		oidTLV(oidShroudedKeyBag),
		ctx0(epi),
		bagAttributes(lkid[:], friendlyName),
	), nil
}

// buildCertBag builds a certBag SafeBag wrapping a DER certificate.
func buildCertBag(certDER []byte, friendlyName string) ([]byte, error) {
	certBag := derSeq(
		oidTLV(oidX509Certificate),
		ctx0(octetString(certDER)),
	)
	lkid := sha1.Sum(certDER)
	return derSeq(
		oidTLV(oidCertBag),
		ctx0(certBag),
		bagAttributes(lkid[:], friendlyName),
	), nil
}

// bagAttributes builds the SafeBag attribute set: localKeyID (SHA-1 of the
// whole certificate DER -- openssl's rule, NOT sha1(SPKI)) on every bag, plus
// an optional friendlyName. SET members are DER-sorted by their encoding.
func bagAttributes(localKeyID []byte, friendlyName string) []byte {
	members := [][]byte{
		derSeq(oidTLV(oidLocalKeyID), derSet(octetString(localKeyID))),
	}
	if friendlyName != "" {
		members = append(members,
			derSeq(oidTLV(oidFriendlyName), derSet(bmpString(friendlyName))))
	}
	sort.Slice(members, func(i, j int) bool { return bytes.Compare(members[i], members[j]) < 0 })
	return derSet(concat(members...))
}

// dataContentInfo wraps a plaintext SafeList: ContentInfo { data, [0] OCTET STRING }.
func dataContentInfo(safeList []byte) []byte {
	return derSeq(oidTLV(oidData), ctx0(octetString(safeList)))
}

// encryptedContentInfo wraps a SafeList in a PKCS#7 EncryptedData ContentInfo:
// ContentInfo { encryptedData, [0] EncryptedData { version 0, EncryptedContentInfo } }.
func encryptedContentInfo(safeList []byte, password string, iter int) ([]byte, error) {
	algID, ct, err := pbes2Encrypt(safeList, password, iter)
	if err != nil {
		return nil, err
	}
	eci := derSeq(oidTLV(oidData), algID, derTag(0x80, ct)) // encryptedContent [0] IMPLICIT
	encData := derSeq(intTLV(0), eci)
	return derSeq(oidTLV(oidEncryptedData), ctx0(encData)), nil
}

// buildMacData builds macData: DigestInfo { algId, digest }, salt, iterations.
// The MAC key comes from the RFC 7292 B.2 KDF (ID=3) over the BMP+NULL password.
func buildMacData(message []byte, password string, iter int) ([]byte, error) {
	salt := make([]byte, macSaltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, err
	}
	key := pkcs12KDF(sha256.New, 3, bmpNull(password), salt, iter, sha256.New().Size())
	mac := hmac.New(sha256.New, key)
	mac.Write(message)
	digestInfo := derSeq(
		derSeq(oidTLV(oidSHA256), nullTLV),
		octetString(mac.Sum(nil)),
	)
	return derSeq(digestInfo, octetString(salt), intTLV(iter)), nil
}

// pbes2Encrypt encrypts plaintext with PBES2 (PBKDF2-HMAC-SHA256 + AES-256-CBC
// with PKCS#7 padding) and returns the AlgorithmIdentifier and raw ciphertext.
// The PBKDF2 password is the RAW password bytes: PKCS#5 has no BMP rule and
// openssl writes raw. Only the MAC uses the BMP encoding.
func pbes2Encrypt(plaintext []byte, password string, iter int) (algID, ciphertext []byte, err error) {
	salt := make([]byte, saltLen)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, nil, err
	}
	iv := make([]byte, ivLen)
	if _, err := io.ReadFull(rand.Reader, iv); err != nil {
		return nil, nil, err
	}
	key := pbkdf2(sha256.New, []byte(password), salt, iter, aesKeyLen)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, nil, err
	}
	padded := pkcs7Pad(plaintext)
	ciphertext = make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	pbkdf2Params := derSeq(
		octetString(salt),
		intTLV(iter),
		derSeq(oidTLV(oidHMACSHA256), nullTLV),
	)
	algID = derSeq(
		oidTLV(oidPBES2),
		derSeq(
			derSeq(oidTLV(oidPBKDF2), pbkdf2Params),       // keyDerivationFunc
			derSeq(oidTLV(oidAES256CBC), octetString(iv)), // keyEncryptionAlgorithm
		),
	)
	return algID, ciphertext, nil
}

// pkcs12KDF is the RFC 7292 B.2 key derivation function. id selects the use
// (3 = MAC). The diversifier D is v/8 copies of id where v is in BITS (v=512),
// i.e. 64 bytes -- treating v as bytes is the classic bug that makes every MAC
// mismatch. pass must already be BMP+NULL encoded for the MAC.
func pkcs12KDF(newHash func() hash.Hash, id byte, pass, salt []byte, iter, n int) []byte {
	u := newHash().Size()
	const v = 64
	D := bytes.Repeat([]byte{id}, v)
	I := append(tile(salt, v), tile(pass, v)...)
	c := (n + u - 1) / u
	out := make([]byte, 0, c*u)
	for i := 0; i < c; i++ {
		h := newHash()
		h.Write(D)
		h.Write(I)
		A := h.Sum(nil)
		for j := 1; j < iter; j++ {
			h.Reset()
			h.Write(A)
			A = h.Sum(nil)
		}
		out = append(out, A...)
		addModV(I, tile(A, v), v)
	}
	return out[:n]
}

// tile repeats s to a multiple of v bytes; the B.2 KDF pads the salt and
// password this way before combining them.
func tile(s []byte, v int) []byte {
	if len(s) == 0 {
		return nil
	}
	n := ((len(s) + v - 1) / v) * v
	out := make([]byte, n)
	for i := range out {
		out[i] = s[i%len(s)]
	}
	return out
}

// addModV adds B to I word-wise mod 2^v, the B.2 KDF's mixing step.
func addModV(I, B []byte, v int) {
	for off := 0; off+v <= len(I); off += v {
		carry := 1
		for j := v - 1; j >= 0; j-- {
			sum := int(I[off+j]) + int(B[j]) + carry
			I[off+j] = byte(sum)
			carry = sum >> 8
		}
	}
}

// pbkdf2 is the standard HMAC-based key derivation (RFC 8018) used by PBES2.
func pbkdf2(newHash func() hash.Hash, pass, salt []byte, iter, keyLen int) []byte {
	hLen := newHash().Size()
	blocks := (keyLen + hLen - 1) / hLen
	out := make([]byte, 0, blocks*hLen)
	for block := 1; block <= blocks; block++ {
		mac := hmac.New(newHash, pass)
		mac.Write(salt)
		mac.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		U := mac.Sum(nil)
		T := append([]byte{}, U...)
		for i := 1; i < iter; i++ {
			mac.Reset()
			mac.Write(U)
			U = mac.Sum(nil)
			for j := range T {
				T[j] ^= U[j]
			}
		}
		out = append(out, T...)
	}
	return out[:keyLen]
}

// bmpNull is the B.1 password encoding for the MAC: UTF-16BE plus a NUL.
func bmpNull(s string) []byte {
	out := make([]byte, 0, 2*len(s)+2)
	for _, r := range s {
		out = append(out, byte(r>>8), byte(r))
	}
	return append(out, 0, 0)
}

// pkcs7Pad pads to a 16-byte block boundary (PKCS#7).
func pkcs7Pad(b []byte) []byte {
	n := 16 - len(b)%16
	out := make([]byte, 0, len(b)+n)
	out = append(out, b...)
	return append(out, bytes.Repeat([]byte{byte(n)}, n)...)
}

// --- minimal DER construction -------------------------------------------
// The archive uses a few encodings encoding/asn1 does not model directly (the
// [0] IMPLICIT primitive ciphertext, the bare SET bagAttributes, BMPString), so
// the structure is assembled from raw TLVs. Leaves use their standard tags.

func derTLV(tag byte, content []byte) []byte {
	out := make([]byte, 0, 2+len(content)+4)
	out = append(out, tag)
	n := len(content)
	switch {
	case n < 128:
		out = append(out, byte(n))
	default:
		var lb []byte
		for x := n; x > 0; x >>= 8 {
			lb = append([]byte{byte(x)}, lb...)
		}
		out = append(out, byte(0x80|len(lb)))
		out = append(out, lb...)
	}
	return append(out, content...)
}

func derSeq(parts ...[]byte) []byte          { return derTLV(0x30, concat(parts...)) }
func derSet(parts ...[]byte) []byte          { return derTLV(0x31, concat(parts...)) }
func derTag(tag byte, content []byte) []byte { return derTLV(tag, content) }
func ctx0(content []byte) []byte             { return derTLV(0xA0, content) } // [0] EXPLICIT
func octetString(b []byte) []byte            { return derTLV(0x04, b) }

var nullTLV = []byte{0x05, 0x00}

func concat(parts ...[]byte) []byte {
	n := 0
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, 0, n)
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// intTLV encodes a non-negative integer with DER's minimal signed encoding.
func intTLV(n int) []byte {
	if n == 0 {
		return derTLV(0x02, []byte{0x00})
	}
	var b []byte
	for x := n; x > 0; x >>= 8 {
		b = append([]byte{byte(x)}, b...)
	}
	if b[0]&0x80 != 0 {
		b = append([]byte{0x00}, b...)
	}
	return derTLV(0x02, b)
}

// bmpString encodes s as a BMPString (UTF-16BE, tag 0x1E).
func bmpString(s string) []byte {
	b := make([]byte, 0, 2*len(s))
	for _, r := range s {
		b = append(b, byte(r>>8), byte(r))
	}
	return derTLV(0x1E, b)
}

// oidTLV encodes an OID (tag 0x06). The first two arcs pack as 40*a+b; later
// arcs are base-128 with the high bit set on every byte but the last.
func oidTLV(oid asn1.ObjectIdentifier) []byte {
	if len(oid) < 2 {
		return derTLV(0x06, []byte{byte(oid[0])})
	}
	content := []byte{byte(40*oid[0] + oid[1])}
	for _, x := range oid[2:] {
		content = append(content, base128(x)...)
	}
	return derTLV(0x06, content)
}

func base128(x int) []byte {
	if x < 128 {
		return []byte{byte(x)}
	}
	var b []byte
	for x > 0 {
		b = append([]byte{byte(x & 0x7f)}, b...)
		x >>= 7
	}
	for i := range b {
		b[i] |= 0x80
	}
	b[len(b)-1] &= 0x7f
	return b
}
