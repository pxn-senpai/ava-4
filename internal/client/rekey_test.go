package client

import (
	"crypto/cipher"
	"crypto/ecdh"
	"testing"

	"tsopen/internal/proto"
)

// setTestKey installs one peer AEAD, as setMediaKeys would.
func (s *Session) setTestKey(id uint32, aead cipher.AEAD) {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()
	if k := s.keys[id]; k != nil {
		k.cur = aead
		return
	}
	s.keys[id] = &peerKeys{cur: aead}
}

// installPeer points our ephemeral key at a fresh pair and installs the
// resulting peer key set for media id 7.
func installPeer(t *testing.T, s *Session, priv *ecdh.PrivateKey) cipher.AEAD {
	t.Helper()
	s.keysMu.Lock()
	s.e2ePriv = priv
	s.keysMu.Unlock()
	peer, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	s.setMediaKeys(proto.MediaKeysResponse{
		MediaID: 1,
		Peers:   []proto.PeerKey{{MediaID: 7, PublicKey: peer.PublicKey().Bytes()}},
	})
	k := s.mediaKey(7)
	if k == nil {
		t.Fatal("peer key missing after install")
	}
	return k
}

// After a rekey, frames sealed with the previous key must still open, and
// frames sealed with the new key must open too.
func TestRekeyKeepsPreviousKeyUsable(t *testing.T) {
	s := New(Options{Codec: "pcm16", Sink: &countSink{}})

	p1, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	old := installPeer(t, s, p1)

	p2, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	installPeer(t, s, p2)

	plain := []byte("frame")
	sealedOld, err := proto.SealMedia(old, 1, 7, plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := proto.OpenMedia(sealedOld, s.mediaAEAD); err != nil {
		t.Fatalf("frame sealed before rekey was rejected: %v", err)
	}

	sealedNew, err := proto.SealMedia(s.mediaKey(7), 1, 7, plain)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := proto.OpenMedia(sealedNew, s.mediaAEAD); err != nil {
		t.Fatalf("frame sealed after rekey was rejected: %v", err)
	}
}
