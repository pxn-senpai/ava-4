package client

import (
	"crypto/cipher"
	"testing"

	"tsopen/internal/proto"
)

// sealFor scales linearly: one AEAD seal per channel member. This measures
// that cost so a sender-key upgrade has a number to beat.
func BenchmarkSealFor(b *testing.B) {
	for _, n := range []int{1, 8, 32} {
		b.Run(itoa(n)+"peers", func(b *testing.B) {
			s := New(Options{Codec: "pcm16", Sink: &countSink{}})
			s.mediaID = 1
			for i := 0; i < n; i++ {
				id := uint32(i + 2)
				key, err := keyForBench(id)
				if err != nil {
					b.Fatal(err)
				}
				s.setTestKey(id, key)
				s.members[itoa(int(id))] = proto.Member{MediaID: id}
			}
			plain := []byte{1, 2, 3, 4, 5, 6, 7, 8}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if got := len(s.sealFor(plain)); got != n {
					b.Fatalf("sealed %d copies, want %d", got, n)
				}
			}
		})
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func keyForBench(_ uint32) (cipher.AEAD, error) {
	peer, err := proto.NewEphemeralKey()
	if err != nil {
		return nil, err
	}
	me, err := proto.NewEphemeralKey()
	if err != nil {
		return nil, err
	}
	return proto.E2EKey(me, peer.PublicKey().Bytes())
}
