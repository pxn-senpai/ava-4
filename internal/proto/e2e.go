package proto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/binary"
	"errors"
)

// End-to-end media encryption.
//
// The signaling path is TLS; the media path is plain UDP and the relay is
// not trusted. Each client generates an ephemeral X25519 key pair, sends
// its public key to the server, and gets every other member's public key
// back. Keys are derived pairwise (our private key, their public key), so
// the server can neither read nor forge media: it only ever sees the
// public halves.
//
// Key	= HKDF-SHA256(X25519(priv, peerPub), salt = min(pubA,pubB)||max(pubA,pubB), info)
// Wire	= version(1) || dst(4) || src(4) || nonce(12) || AES-256-GCM(inner)
//
// dst/src stay in the clear so the relay can route without a key. Both are
// authenticated as AAD, so the relay cannot redirect or impersonate.
// Ceiling: one sealed copy per recipient. Upgrade: sender keys
// (SFrame-style) once channels exceed a handful of members.

const (
	MediaVersion = 2
	nonceLen     = 12
	gcmTagLen    = 16
	routeLen     = 1 + 4 + 4
	// MediaOverhead is version + dst + src + nonce + GCM tag.
	MediaOverhead = routeLen + nonceLen + gcmTagLen
)

var (
	ErrMediaAuth = errors.New("media: authentication failed")
	ErrMediaKey  = errors.New("media: no key for sender")
	ErrMediaVer  = errors.New("media: unsupported version")
)

// E2EKey derives one pairwise AEAD from an ephemeral private key and a
// peer's public key. The salt is order-independent so both sides agree.
func E2EKey(priv *ecdh.PrivateKey, peerPub []byte) (cipher.AEAD, error) {
	pub, err := ecdh.X25519().NewPublicKey(peerPub)
	if err != nil {
		return nil, err
	}
	shared, err := priv.ECDH(pub)
	if err != nil {
		return nil, err
	}
	mine := priv.PublicKey().Bytes()
	lo, hi := mine, peerPub
	if bytesCompare(lo, hi) > 0 {
		lo, hi = hi, lo
	}
	salt := make([]byte, 0, len(lo)+len(hi))
	salt = append(salt, lo...)
	salt = append(salt, hi...)
	key := hkdfSHA256(shared, salt, []byte("tsopen-media-v2"), 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// NewEphemeralKey returns a fresh X25519 private key.
func NewEphemeralKey() (*ecdh.PrivateKey, error) {
	return ecdh.X25519().GenerateKey(rand.Reader)
}

// MediaRoute reads the cleartext routing fields of a sealed frame.
func MediaRoute(b []byte) (dst, src uint32, ok bool) {
	if len(b) < routeLen || b[0] != MediaVersion {
		return 0, 0, false
	}
	return binary.LittleEndian.Uint32(b[1:]), binary.LittleEndian.Uint32(b[5:]), true
}

// IsSealed reports whether b is an E2E frame (vs a legacy plain one).
func IsSealed(b []byte) bool { return len(b) > 0 && b[0] == MediaVersion }

// SealMedia encrypts an already-marshaled media frame for one recipient.
func SealMedia(aead cipher.AEAD, dst, src uint32, plain []byte) ([]byte, error) {
	out := make([]byte, routeLen+nonceLen, MediaOverhead+len(plain))
	out[0] = MediaVersion
	binary.LittleEndian.PutUint32(out[1:], dst)
	binary.LittleEndian.PutUint32(out[5:], src)
	nonce := out[routeLen : routeLen+nonceLen]
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(out, nonce, plain, out[:routeLen]), nil
}

// OpenMedia decrypts a sealed frame. getAEAD maps the sender's media id to
// the pairwise key; a nil result means we have no key for that peer.
func OpenMedia(b []byte, getAEAD func(src uint32) cipher.AEAD) (src uint32, plain []byte, err error) {
	if len(b) < MediaOverhead {
		return 0, nil, ErrShort
	}
	if b[0] != MediaVersion {
		return 0, nil, ErrMediaVer
	}
	src = binary.LittleEndian.Uint32(b[5:])
	aead := getAEAD(src)
	if aead == nil {
		return 0, nil, ErrMediaKey
	}
	nonce := b[routeLen : routeLen+nonceLen]
	plain, err = aead.Open(nil, nonce, b[routeLen+nonceLen:], b[:routeLen])
	if err != nil {
		return 0, nil, ErrMediaAuth
	}
	return src, plain, nil
}

func bytesCompare(a, b []byte) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	}
	return 0
}
