package proto

import (
	"crypto/cipher"
	"testing"
)

func getter(m map[uint32]cipher.AEAD) func(uint32) cipher.AEAD {
	return func(id uint32) cipher.AEAD { return m[id] }
}

func TestE2EKeyAgreement(t *testing.T) {
	privA, _ := NewEphemeralKey()
	privB, _ := NewEphemeralKey()
	a, err := E2EKey(privA, privB.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}
	b, err := E2EKey(privB, privA.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}

	frame := []byte("opaque audio frame")
	sealed, err := SealMedia(a, 7, 3, frame)
	if err != nil {
		t.Fatal(err)
	}
	if !IsSealed(sealed) {
		t.Fatal("sealed frame not marked with the media version")
	}
	dst, src, ok := MediaRoute(sealed)
	if !ok || dst != 7 || src != 3 {
		t.Fatalf("route = %d/%d/%v, want 7/3/true", dst, src, ok)
	}
	if got := len(sealed); got != MediaOverhead+len(frame) {
		t.Fatalf("sealed length = %d, want %d", got, MediaOverhead+len(frame))
	}

	// The recipient's key map is indexed by the sender's media id.
	gotSrc, plain, err := OpenMedia(sealed, getter(map[uint32]cipher.AEAD{3: b}))
	if err != nil {
		t.Fatal(err)
	}
	if gotSrc != 3 || string(plain) != string(frame) {
		t.Fatalf("opened %d/%q, want 3/%q", gotSrc, plain, frame)
	}

	// Every frame must use a fresh nonce.
	again, _ := SealMedia(a, 7, 3, frame)
	if string(again[routeLen:routeLen+nonceLen]) == string(sealed[routeLen:routeLen+nonceLen]) {
		t.Fatal("nonce repeated between frames")
	}
}

func TestE2ERejectsTamperAndWrongKey(t *testing.T) {
	privA, _ := NewEphemeralKey()
	privB, _ := NewEphemeralKey()
	a, _ := E2EKey(privA, privB.PublicKey().Bytes())
	b, _ := E2EKey(privB, privA.PublicKey().Bytes())
	keys := getter(map[uint32]cipher.AEAD{3: b})

	sealed, err := SealMedia(a, 7, 3, []byte("payload"))
	if err != nil {
		t.Fatal(err)
	}

	flipped := append([]byte(nil), sealed...)
	flipped[len(flipped)-1] ^= 1
	if _, _, err := OpenMedia(flipped, keys); err != ErrMediaAuth {
		t.Fatalf("tampered payload err = %v, want ErrMediaAuth", err)
	}

	// dst is authenticated: the relay cannot redirect a frame.
	moved := append([]byte(nil), sealed...)
	moved[1] = 9
	if _, _, err := OpenMedia(moved, keys); err != ErrMediaAuth {
		t.Fatalf("redirected frame err = %v, want ErrMediaAuth", err)
	}

	if _, _, err := OpenMedia(sealed, getter(nil)); err != ErrMediaKey {
		t.Fatalf("missing key err = %v, want ErrMediaKey", err)
	}
	if _, _, err := OpenMedia([]byte{MediaVersion, 1}, keys); err != ErrShort {
		t.Fatalf("short frame err = %v, want ErrShort", err)
	}
	if _, _, err := OpenMedia(append([]byte{MediaVersion + 1}, sealed[1:]...), keys); err != ErrMediaVer {
		t.Fatalf("bad version err = %v, want ErrMediaVer", err)
	}

	// A third party with a different key cannot read it.
	privC, _ := NewEphemeralKey()
	c, _ := E2EKey(privC, privB.PublicKey().Bytes())
	if _, _, err := OpenMedia(sealed, getter(map[uint32]cipher.AEAD{3: c})); err != ErrMediaAuth {
		t.Fatalf("wrong key err = %v, want ErrMediaAuth", err)
	}
}
