package proto

import "testing"

func TestMediaHeaderRoundTrip(t *testing.T) {
	in := MediaHeader{Sender: 7, Channel: 3, Seq: 42, TS: 960, Kind: MediaKindAudio, Payload: []byte{1, 2, 3}}
	out, err := ParseMedia(in.Marshal())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if out.Sender != in.Sender || out.Channel != in.Channel || out.Seq != in.Seq ||
		out.TS != in.TS || out.Kind != in.Kind || len(out.Payload) != len(in.Payload) {
		t.Fatalf("mismatch: %+v != %+v", out, in)
	}
}

func TestParseMediaRejectsShort(t *testing.T) {
	if _, err := ParseMedia(make([]byte, HeaderLen-1)); err != ErrShort {
		t.Fatalf("want ErrShort, got %v", err)
	}
	h := MediaHeader{Kind: MediaKindAudio, Payload: []byte{1, 2, 3}}
	b := h.Marshal()
	if _, err := ParseMedia(b[:len(b)-1]); err != ErrShort {
		t.Fatalf("want ErrShort on truncated payload, got %v", err)
	}
}

func TestJitterBufferInOrder(t *testing.T) {
	jb := NewJitterBuffer(2)
	var got [][]byte
	for i := uint32(0); i < 6; i++ {
		ready, lost := jb.Push(i, []byte{byte(i)})
		if lost != 0 {
			t.Fatalf("seq %d: unexpected loss %d", i, lost)
		}
		got = append(got, ready...)
	}
	got = append(got, jb.Flush()...)
	for i, p := range got {
		if len(p) != 1 || p[0] != byte(i) {
			t.Fatalf("frame %d out of order: %v", i, p)
		}
	}
}

func TestJitterBufferReordersAndCountsLoss(t *testing.T) {
	jb := NewJitterBuffer(2)
	// 0 plays at once; 2 and 3 arrive before 1 and must wait for it.
	var got [][]byte
	collect := func(ready [][]byte) { got = append(got, ready...) }
	ready, lost := jb.Push(0, []byte{0})
	collect(ready)
	if lost != 0 {
		t.Fatalf("unexpected loss %d", lost)
	}
	ready, _ = jb.Push(2, []byte{2})
	collect(ready)
	ready, _ = jb.Push(3, []byte{3})
	collect(ready)
	ready, lost = jb.Push(1, []byte{1})
	collect(ready)
	if lost != 0 {
		t.Fatalf("unexpected loss %d", lost)
	}
	if len(got) != 4 {
		t.Fatalf("want 4 frames played, got %d", len(got))
	}
	for i, p := range got {
		if p[0] != byte(i) {
			t.Fatalf("frame %d = %d, want %d (out of order)", i, p[0], i)
		}
	}
	// A gap wider than depth is declared lost instead of stalling forever.
	if _, lost := jb.Push(10, []byte{10}); lost == 0 {
		t.Fatal("want loss reported for a gap wider than depth")
	}
}

func TestJitterBufferDropsLate(t *testing.T) {
	jb := NewJitterBuffer(1)
	jb.Push(0, []byte{0})
	jb.Push(1, []byte{1}) // releases 0 and 1, target now 2
	if ready, _ := jb.Push(1, []byte{1}); len(ready) != 0 {
		t.Fatalf("late packet should be dropped, got %d", len(ready))
	}
}

func TestJitterBufferSurvivesSeqWrap(t *testing.T) {
	jb := NewJitterBuffer(2)
	start := ^uint32(0) - 2 // 0xFFFFFFFD
	for i := uint32(0); i < 8; i++ {
		if _, lost := jb.Push(start+i, []byte{byte(i)}); lost != 0 {
			t.Fatalf("wrap: unexpected loss at %d", i)
		}
	}
}
