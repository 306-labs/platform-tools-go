package auth

import (
	"path/filepath"
	"testing"
)

func TestKeyRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "adbkey")
	k, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if !k.priv.Equal(k2.priv) {
		t.Fatal("reloaded key differs")
	}

	line := k.PublicKey()
	pub, err := DecodePublicKey(append(line, 0))
	if err != nil {
		t.Fatal(err)
	}
	if !pub.Equal(&k.priv.PublicKey) {
		t.Fatal("decoded public key differs")
	}

	token := []byte("01234567890123456789")
	sig, err := k.Sign(token)
	if err != nil {
		t.Fatal(err)
	}
	if !Verify(pub, token, sig) {
		t.Fatal("signature rejected")
	}
	if Verify(pub, []byte("0123456789012345678X"), sig) {
		t.Fatal("signature accepted for wrong token")
	}
}
