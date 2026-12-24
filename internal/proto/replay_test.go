package proto

import "testing"

func TestReplayWindowRejectsDuplicates(t *testing.T) {
	w := NewReplayWindow(8)
	for _, seq := range []uint32{10, 11, 12} {
		if !w.Accept(seq) {
			t.Fatalf("seq %d should be fresh", seq)
		}
		if w.Accept(seq) {
			t.Fatalf("seq %d replayed but accepted", seq)
		}
	}
}

func TestReplayWindowAllowsReordering(t *testing.T) {
	w := NewReplayWindow(8)
	w.Accept(20)
	if !w.Accept(18) {
		t.Fatal("out-of-order but fresh seq rejected")
	}
	if w.Accept(18) {
		t.Fatal("replayed out-of-order seq accepted")
	}
	if !w.Accept(19) {
		t.Fatal("gap fill rejected")
	}
}

func TestReplayWindowRejectsTooOld(t *testing.T) {
	w := NewReplayWindow(4)
	w.Accept(100)
	if w.Accept(90) {
		t.Fatal("seq far below window accepted")
	}
	if !w.Accept(97) {
		t.Fatal("seq inside window rejected")
	}
}

func TestReplayWindowSlidesForward(t *testing.T) {
	w := NewReplayWindow(4)
	w.Accept(1)
	w.Accept(2)
	w.Accept(10) // big jump resets history
	if w.Accept(2) {
		t.Fatal("stale seq accepted after jump")
	}
	if !w.Accept(9) {
		t.Fatal("fresh seq after jump rejected")
	}
}

func TestReplayWindowWraps(t *testing.T) {
	w := NewReplayWindow(8)
	hi := ^uint32(0) - 1 // near max uint32
	w.Accept(hi)
	if !w.Accept(hi + 1) {
		t.Fatal("seq across uint32 wrap rejected")
	}
	if w.Accept(hi) {
		t.Fatal("replay across wrap accepted")
	}
}
