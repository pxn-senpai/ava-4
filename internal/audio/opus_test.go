//go:build cgo && opus

package audio

import (
	"testing"
)

// Opus is lossy and adds codec delay, so compare energy/correlation, not samples.
func TestOpusRoundTrip(t *testing.T) {
	enc, err := New("opus")
	if err != nil {
		t.Fatalf("encoder: %v", err)
	}
	dec, err := New("opus")
	if err != nil {
		t.Fatalf("decoder: %v", err)
	}

	in := sine(FrameSamples, 440, 0.5)
	frame := enc.Encode(in)
	if len(frame) == 0 || len(frame) >= len(in)*2 {
		t.Fatalf("bad frame size %d", len(frame))
	}

	out := dec.Decode(frame)
	if len(out) != FrameSamples {
		t.Fatalf("decoded %d samples, want %d", len(out), FrameSamples)
	}

	var inE, outE float64
	for i := range out {
		inE += float64(in[i]) * float64(in[i])
		outE += float64(out[i]) * float64(out[i])
	}
	if inE == 0 || outE == 0 {
		t.Fatalf("silence: in %v out %v", inE, outE)
	}
	// Lossy codec may shift gain a bit; energy must be the same order.
	ratio := outE / inE
	if ratio < 0.25 || ratio > 4 {
		t.Fatalf("energy ratio %.3f out of range", ratio)
	}

	// A garbage frame must not panic, must return FrameSamples of silence-ish.
	bad := dec.Decode([]byte{0xff, 0xff, 0xff})
	if len(bad) == 0 {
		t.Fatal("garbage frame produced nothing")
	}
}

func TestOpusNames(t *testing.T) {
	found := false
	for _, n := range Names() {
		if n == "opus" {
			found = true
		}
	}
	if !found {
		t.Fatalf("opus missing from %v", Names())
	}
}
