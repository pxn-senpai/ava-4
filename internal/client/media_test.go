package client

import (
	"crypto/cipher"
	"testing"

	"tsopen/internal/proto"
)

type countSink struct{ n int }

func (c *countSink) Play(pcm []int16) { c.n++ }

// Same sealed frame twice: the second copy must not reach the sink.
func TestReplayedMediaFrameIsDropped(t *testing.T) {
	peer, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	me, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := proto.E2EKey(me, peer.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}

	sink := &countSink{}
	s := New(Options{Codec: "pcm16", Sink: sink})
	s.setTestKey(7, key)

	plain := (&proto.MediaHeader{
		Kind:    proto.MediaKindAudio,
		Sender:  7,
		Seq:     1,
		Payload: []byte{1, 2, 3, 4},
	}).Marshal()
	frame, err := proto.SealMedia(key, s.mediaID, 7, plain)
	if err != nil {
		t.Fatal(err)
	}

	s.onMedia(frame)
	if sink.n == 0 {
		t.Fatal("first frame was not played")
	}
	played := sink.n
	s.onMedia(frame)
	if sink.n != played {
		t.Fatalf("replayed frame reached the sink: %d -> %d", played, sink.n)
	}
	if s.badMedia.Load() == 0 {
		t.Fatal("replay was not counted as bad media")
	}
}

// The sealed src field is authenticated, the inner header sender is not.
// A peer able to seal for us must not be able to claim someone else's id
// and poison their replay window.
func TestInnerSenderMustMatchSealedSrc(t *testing.T) {
	peer, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	me, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	key, err := proto.E2EKey(me, peer.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}

	sink := &countSink{}
	s := New(Options{Codec: "pcm16", Sink: sink})
	s.setTestKey(7, key)

	plain := (&proto.MediaHeader{
		Kind:    proto.MediaKindAudio,
		Sender:  9, // not the peer that actually sealed it
		Seq:     1,
		Payload: []byte{1, 2, 3, 4},
	}).Marshal()
	frame, err := proto.SealMedia(key, s.mediaID, 7, plain)
	if err != nil {
		t.Fatal(err)
	}

	s.onMedia(frame)
	if sink.n != 0 {
		t.Fatalf("frame with spoofed inner sender was played: %d", sink.n)
	}
	if s.badMedia.Load() == 0 {
		t.Fatal("spoofed sender was not counted as bad media")
	}
}

// Two senders each start at seq 0. They must not share one replay window,
// or the second speaker's first frames are dropped as duplicates.
func TestSendersDoNotShareReplayWindow(t *testing.T) {
	sink := &countSink{}
	s := New(Options{Codec: "pcm16", Sink: sink})

	for _, sender := range []uint32{5, 8} {
		key, err := keyFor(t, sender)
		if err != nil {
			t.Fatal(err)
		}
		s.setTestKey(sender, key)
		plain := (&proto.MediaHeader{
			Kind:    proto.MediaKindAudio,
			Sender:  sender,
			Seq:     1,
			Payload: []byte{1, 2, 3, 4},
		}).Marshal()
		frame, err := proto.SealMedia(key, s.mediaID, sender, plain)
		if err != nil {
			t.Fatal(err)
		}
		s.onMedia(frame)
	}
	if sink.n != 2 {
		t.Fatalf("expected both senders to be played, got %d", sink.n)
	}
	if s.badMedia.Load() != 0 {
		t.Fatalf("unexpected bad media: %d", s.badMedia.Load())
	}
}

// An unsealed frame has no authenticated identity: anyone could send one
// claiming any sender. It must never be played.
func TestUnsealedMediaFrameIsRejected(t *testing.T) {
	sink := &countSink{}
	s := New(Options{Codec: "pcm16", Sink: sink})

	plain := (&proto.MediaHeader{
		Kind:    proto.MediaKindAudio,
		Sender:  7, // arbitrary: no key, no authentication
		Seq:     1,
		Payload: []byte{1, 2, 3, 4},
	}).Marshal()

	s.onMedia(plain)
	if sink.n != 0 {
		t.Fatalf("unsealed frame was played: %d", sink.n)
	}
	if s.badMedia.Load() == 0 {
		t.Fatal("unsealed frame was not counted as bad media")
	}
}

func keyFor(t *testing.T, _ uint32) (cipher.AEAD, error) {
	t.Helper()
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
