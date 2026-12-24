package proto

import (
	"bytes"
	"testing"
)

func makeJPEG(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i*7 + 1)
	}
	return out
}

func TestSplitVideoRoundTrip(t *testing.T) {
	jpeg := makeJPEG(2*VideoChunk + 37)
	frags := SplitVideo(9, jpeg)
	if len(frags) != 3 {
		t.Fatalf("frags = %d, want 3", len(frags))
	}
	// Seq must differ per fragment or a replay window drops all but the first.
	seen := map[uint32]bool{}
	for _, f := range frags {
		if seen[f.Seq] {
			t.Fatalf("duplicate seq %d across fragments", f.Seq)
		}
		seen[f.Seq] = true
		if f.TS != 9 {
			t.Fatalf("ts = %d, want frame id 9", f.TS)
		}
	}
	var ra VideoReassembler
	var got []byte
	for _, f := range frags {
		if out, ok := ra.Push(f); ok {
			got = out
		}
	}
	if !bytes.Equal(got, jpeg) {
		t.Fatalf("reassembled %d bytes, want %d", len(got), len(jpeg))
	}
}

func TestVideoReassemblesOutOfOrder(t *testing.T) {
	jpeg := makeJPEG(3*VideoChunk + 11)
	frags := SplitVideo(1, jpeg)
	var ra VideoReassembler
	var got []byte
	for i := len(frags) - 1; i >= 0; i-- {
		if out, ok := ra.Push(frags[i]); ok {
			got = out
		}
	}
	if !bytes.Equal(got, jpeg) {
		t.Fatal("out-of-order fragments did not reassemble")
	}
}

func TestVideoDroppedFragmentReturnsNothing(t *testing.T) {
	jpeg := makeJPEG(3 * VideoChunk)
	frags := SplitVideo(1, jpeg)
	var ra VideoReassembler
	for i, f := range frags {
		if i == 1 {
			continue // lose the middle fragment
		}
		if out, ok := ra.Push(f); ok {
			t.Fatalf("complete frame returned with a fragment missing (%d bytes)", len(out))
		}
	}
}

func TestVideoDuplicateFragmentIgnored(t *testing.T) {
	jpeg := makeJPEG(2 * VideoChunk)
	frags := SplitVideo(4, jpeg)
	if len(frags) != 2 {
		t.Fatalf("frags = %d, want 2", len(frags))
	}
	var ra VideoReassembler
	ra.Push(frags[0])
	ra.Push(frags[0]) // duplicate index must not count twice
	out, ok := ra.Push(frags[1])
	if !ok || !bytes.Equal(out, jpeg) {
		t.Fatal("duplicate fragment confused the reassembler")
	}
}

func TestVideoRejectsBadInput(t *testing.T) {
	if f := SplitVideo(1, nil); f != nil {
		t.Fatal("empty frame accepted")
	}
	if f := SplitVideo(1, make([]byte, MaxVideoFrame+1)); f != nil {
		t.Fatal("oversized frame accepted")
	}
	var ra VideoReassembler
	if _, ok := ra.Push(MediaHeader{Kind: MediaKindAudio, Payload: []byte{0, 1, 2}}); ok {
		t.Fatal("audio kind accepted as video")
	}
	if _, ok := ra.Push(MediaHeader{Kind: MediaKindVideo, Payload: []byte{0, 1}}); ok {
		t.Fatal("truncated fragment accepted")
	}
	// idx >= count
	if _, ok := ra.Push(MediaHeader{Kind: MediaKindVideo, Payload: []byte{3, 2, 9}}); ok {
		t.Fatal("out-of-range fragment index accepted")
	}
}

func TestVideoNewFrameDiscardsPartial(t *testing.T) {
	a := makeJPEG(VideoChunk * 2)
	b := makeJPEG(VideoChunk*2 + 3)
	fa := SplitVideo(1, a)
	fb := SplitVideo(2, b)
	var ra VideoReassembler
	ra.Push(fa[0]) // partial frame 1
	var got []byte
	for _, f := range fb {
		if out, ok := ra.Push(f); ok {
			got = out
		}
	}
	if !bytes.Equal(got, b) {
		t.Fatal("stale partial frame leaked into the next frame")
	}
}
