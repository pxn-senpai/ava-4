package client

import (
	"bytes"
	"testing"

	"tsopen/internal/proto"
)

// End-to-end receive path: sealed fragments of one JPEG go through onMedia
// and the reassembled frame reaches VideoSink exactly once, with sender id.
func TestVideoFragmentsReachSink(t *testing.T) {
	peer, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	me, err := proto.NewEphemeralKey()
	if err != nil {
		t.Fatal(err)
	}
	// Seal with peer's private key + our public key, matching media_test.go.
	pkey, err := proto.E2EKey(peer, me.PublicKey().Bytes())
	if err != nil {
		t.Fatal(err)
	}

	var got [][]byte
	var senders []uint32
	s := New(Options{VideoSink: func(from uint32, jpeg []byte) {
		senders = append(senders, from)
		got = append(got, append([]byte(nil), jpeg...))
	}})
	s.setTestKey(7, pkey)

	jpeg := make([]byte, proto.VideoChunk*2+9)
	for i := range jpeg {
		jpeg[i] = byte(i*3 + 5)
	}
	for _, h := range proto.SplitVideo(1, jpeg) {
		h.Sender = 7
		sealed, err := proto.SealMedia(pkey, s.mediaID, 7, h.Marshal())
		if err != nil {
			t.Fatal(err)
		}
		s.onMedia(sealed)
	}
	if len(got) != 1 {
		t.Fatalf("sink got %d frames, want 1", len(got))
	}
	if !bytes.Equal(got[0], jpeg) {
		t.Fatal("reassembled frame differs from the one sent")
	}
	if senders[0] != 7 {
		t.Fatalf("sender = %d, want 7", senders[0])
	}
}

// A fragment that belongs to an older frame must not reset the frame being
// assembled.
func TestVideoStaleFragmentDoesNotResetCurrent(t *testing.T) {
	var got [][]byte
	s := New(Options{VideoSink: func(_ uint32, jpg []byte) { got = append(got, jpg) }})

	jpeg := make([]byte, proto.VideoChunk*2)
	for i := range jpeg {
		jpeg[i] = byte(i)
	}
	cur := proto.SplitVideo(5, jpeg)
	old := proto.SplitVideo(4, jpeg)

	// current frame fragment 0, then a stale frame-4 fragment, then rest.
	s.onVideo(cur[0])
	s.onVideo(old[0])
	s.onVideo(cur[1])
	if len(got) != 1 || !bytes.Equal(got[0], jpeg) {
		t.Fatalf("stale fragment broke the current frame (frames=%d)", len(got))
	}
	if s.badMedia.Load() == 0 {
		t.Fatal("stale fragment was not counted as bad media")
	}
}

func TestVideoSinkNilDropsFrame(t *testing.T) {
	s := New(Options{})
	jpeg := make([]byte, proto.VideoChunk*2+1)
	for _, h := range proto.SplitVideo(1, jpeg) {
		h.Sender = 7
		s.onVideo(h) // must not panic with a nil sink
	}
}
