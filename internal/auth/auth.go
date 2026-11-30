// Package auth handles adb RSA keys: the adbkey file and Android's public key encoding.
package auth

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/user"
	"path/filepath"
	"time"
)

const (
	keyBits  = 2048
	keyBytes = keyBits / 8
	// modulus_size_words, n0inv, modulus, rr, exponent
	encodedLen = 4 + 4 + keyBytes + keyBytes + 4
)

type Key struct {
	priv *rsa.PrivateKey
}

// DefaultPath is the key stock adb uses, so already-authorized devices keep working.
func DefaultPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".android", "adbkey")
}

// RSAPublic returns the public half of the key.
func (k *Key) RSAPublic() *rsa.PublicKey { return &k.priv.PublicKey }

// Certificate wraps the key in a self-signed certificate for TLS connections.
// adbd ignores everything in it but the public key.
func (k *Key) Certificate() (tls.Certificate, error) {
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{Country: []string{"US"}, Organization: []string{"Android"}, CommonName: "Adb"},
		NotBefore:    time.Now().Add(-24 * time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
		IsCA:         true,

		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.priv.PublicKey, k.priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k.priv}, nil
}

func Generate() (*Key, error) {
	priv, err := rsa.GenerateKey(rand.Reader, keyBits)
	if err != nil {
		return nil, err
	}
	return &Key{priv}, nil
}

func Load(path string) (*Key, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s: not a PEM file", path)
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if priv, ok := k.(*rsa.PrivateKey); ok {
			return &Key{priv}, nil
		}
		return nil, fmt.Errorf("%s: not an RSA key", path)
	}
	priv, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &Key{priv}, nil
}

// LoadOrCreate loads the key at path, generating it (and path.pub) if missing.
func LoadOrCreate(path string) (*Key, error) {
	k, err := Load(path)
	if !errors.Is(err, os.ErrNotExist) {
		return k, err
	}
	if k, err = Generate(); err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(k.priv)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, err
	}
	pemData := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(path, pemData, 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(path+".pub", k.PublicKey(), 0o644); err != nil {
		return nil, err
	}
	return k, nil
}

// Sign answers an AUTH token. adbd treats the 20-byte token as a SHA-1 digest.
func (k *Key) Sign(token []byte) ([]byte, error) {
	return rsa.SignPKCS1v15(nil, k.priv, crypto.SHA1, token)
}

// PublicKey returns the "<base64> user@host" line sent to the device and stored in adbkey.pub.
func (k *Key) PublicKey() []byte {
	name := "unknown"
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	host, err := os.Hostname()
	if err != nil {
		host = "unknown"
	}
	return fmt.Appendf(EncodePublicKey(&k.priv.PublicKey), " %s@%s", name, host)
}

func putLE(dst []byte, v *big.Int) {
	b := v.FillBytes(make([]byte, len(dst)))
	for i := range b {
		dst[i] = b[len(b)-1-i]
	}
}

func getLE(src []byte) *big.Int {
	b := make([]byte, len(src))
	for i := range src {
		b[i] = src[len(src)-1-i]
	}
	return new(big.Int).SetBytes(b)
}

// EncodePublicKey produces Android's base64 RSAPublicKey struct, which carries
// the Montgomery parameters n0inv and rr alongside the modulus.
func EncodePublicKey(pub *rsa.PublicKey) []byte {
	r32 := new(big.Int).Lsh(big.NewInt(1), 32)
	n0inv := new(big.Int).ModInverse(new(big.Int).Mod(pub.N, r32), r32)
	n0inv.Sub(r32, n0inv)
	rr := new(big.Int).Lsh(big.NewInt(1), 2*keyBits)
	rr.Mod(rr, pub.N)

	raw := make([]byte, encodedLen)
	le := binary.LittleEndian
	le.PutUint32(raw[0:], keyBytes/4)
	le.PutUint32(raw[4:], uint32(n0inv.Uint64()))
	putLE(raw[8:8+keyBytes], pub.N)
	putLE(raw[8+keyBytes:8+2*keyBytes], rr)
	le.PutUint32(raw[8+2*keyBytes:], uint32(pub.E))

	out := make([]byte, base64.StdEncoding.EncodedLen(len(raw)))
	base64.StdEncoding.Encode(out, raw)
	return out
}

// DecodePublicKey parses a public key line as sent in AUTH RSAPUBLICKEY.
func DecodePublicKey(line []byte) (*rsa.PublicKey, error) {
	line = bytes.TrimRight(line, "\x00")
	if i := bytes.IndexAny(line, " \t\n"); i >= 0 {
		line = line[:i]
	}
	raw, err := base64.StdEncoding.DecodeString(string(line))
	if err != nil {
		return nil, err
	}
	le := binary.LittleEndian
	if len(raw) != encodedLen || le.Uint32(raw) != keyBytes/4 {
		return nil, errors.New("adb: malformed public key")
	}
	return &rsa.PublicKey{
		N: getLE(raw[8 : 8+keyBytes]),
		E: int(le.Uint32(raw[8+2*keyBytes:])),
	}, nil
}

func Verify(pub *rsa.PublicKey, token, sig []byte) bool {
	return rsa.VerifyPKCS1v15(pub, crypto.SHA1, token, sig) == nil
}
