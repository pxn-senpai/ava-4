package proto

import (
	"crypto/hmac"
	"crypto/sha256"
)

// hkdfSHA256 is RFC 5869 HKDF (extract + expand) with SHA-256. Go 1.22
// has no crypto/hkdf, and this is the only use, so it lives here.
func hkdfSHA256(secret, salt, info []byte, n int) []byte {
	if len(salt) == 0 {
		salt = make([]byte, sha256.Size)
	}
	prkMac := hmac.New(sha256.New, salt)
	prkMac.Write(secret)
	prk := prkMac.Sum(nil)

	out := make([]byte, 0, n)
	var prev []byte
	for i := byte(1); len(out) < n; i++ {
		m := hmac.New(sha256.New, prk)
		m.Write(prev)
		m.Write(info)
		m.Write([]byte{i})
		prev = m.Sum(nil)
		out = append(out, prev...)
	}
	return out[:n]
}
