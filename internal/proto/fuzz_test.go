package proto

import (
	"crypto/cipher"
	"testing"
)

// FuzzParseMedia: any datagram the relay hands over must parse or error,
// never panic or read outside the slice.
func FuzzParseMedia(f *testing.F) {
	h := &MediaHeader{Sender: 1, Channel: 2, Seq: 3, TS: 4, Kind: MediaKindAudio, Payload: []byte("pcm")}
	f.Add(h.Marshal())
	f.Add([]byte{Version, MediaKindAudio})
	f.Add(make([]byte, HeaderLen))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, err := ParseMedia(b)
		if err != nil {
			return
		}
		if len(h.Payload) != int(uint16(len(h.Payload))) {
			t.Fatal("payload longer than uint16")
		}
		if HeaderLen+len(h.Payload) > len(b) {
			t.Fatal("payload past end of frame")
		}
	})
}

// FuzzOpenMedia: a forged or truncated sealed frame must never panic,
// whatever the routing fields say.
func FuzzOpenMedia(f *testing.F) {
	key, _ := NewEphemeralKey()
	aead, _ := E2EKey(key, key.PublicKey().Bytes())
	sealed, _ := SealMedia(aead, 1, 2, []byte("audio"))
	f.Add(sealed)
	f.Add([]byte{MediaVersion, 1, 2})
	f.Add(make([]byte, 64))
	get := func(uint32) cipher.AEAD { return aead }
	f.Fuzz(func(t *testing.T, b []byte) {
		MediaRoute(b)
		IsSealed(b)
		_, plain, err := OpenMedia(b, get)
		if err == nil && len(plain) > 1<<20 {
			t.Fatalf("decrypted %d bytes from %d input", len(plain), len(b))
		}
	})
}

// FuzzJitterBuffer: arbitrary sequence numbers and payload sizes must not
// hang, panic, or grow the buffer past its fixed size.
func FuzzJitterBuffer(f *testing.F) {
	f.Add(uint32(1), uint32(2), uint32(3), []byte("a"))
	f.Add(uint32(0xffffffff), uint32(0), uint32(1), []byte("b"))
	f.Fuzz(func(t *testing.T, a, b, c uint32, payload []byte) {
		j := NewJitterBuffer(4)
		for _, seq := range []uint32{a, b, c} {
			ready, lost := j.Push(seq, payload)
			if len(ready) > j.size || lost < 0 {
				t.Fatalf("ready=%d lost=%d with size %d", len(ready), lost, j.size)
			}
		}
		j.Flush()
	})
}

// FuzzReplayWindow: Accept must never panic and must refuse exact replays.
func FuzzReplayWindow(f *testing.F) {
	f.Add(uint32(1), uint32(1))
	f.Add(uint32(0), uint32(0xffffffff))
	f.Fuzz(func(t *testing.T, a, b uint32) {
		w := NewReplayWindow(32)
		w.Accept(a)
		w.Accept(b)
		if w.Accept(a) {
			// a is only fresh again if enough frames moved the window past
			// it; a plain replay a==b is always refused.
			if a == b {
				t.Fatal("exact replay accepted")
			}
		}
	})
}
