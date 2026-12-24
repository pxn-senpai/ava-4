package audio

import (
	"math"
	"testing"
)

func sine(n int, hz float64, amp float64) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(amp * math.Sin(2*math.Pi*hz*float64(i)/SampleRate) * 32767)
	}
	return out
}

// Round-trip through a codec must keep length and stay close to the input.
func TestCodecRoundTrip(t *testing.T) {
	in := sine(FrameSamples, 440, 0.5)
	tol := map[string]float64{"pcm16": 0, "adpcm": 0.15}
	for _, name := range Names() {
		if name == "opus" {
			continue // 20 ms of Opus is lossy in a different way; covered by its own build
		}
		enc, err := New(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		dec, err := New(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out := dec.Decode(enc.Encode(in))
		if len(out) != len(in) {
			t.Fatalf("%s: len %d != %d", name, len(out), len(in))
		}
		var maxErr float64
		for i := range in {
			d := math.Abs(float64(in[i]) - float64(out[i]))
			if d > maxErr {
				maxErr = d
			}
		}
		if maxErr > tol[name]*32767 {
			t.Fatalf("%s: max error %.0f over tolerance", name, maxErr)
		}
	}
}

func TestUnknownCodec(t *testing.T) {
	if _, err := New("nope"); err == nil {
		t.Fatal("want error for unknown codec")
	}
}

// ADPCM is stateful: encoding two frames in a row must still decode in order.
func TestADPCMStreaming(t *testing.T) {
	enc, dec := NewADPCM(), NewADPCM()
	sig := sine(FrameSamples*2, 300, 0.4)
	var got []int16
	for i := 0; i < len(sig); i += FrameSamples {
		got = append(got, dec.Decode(enc.Encode(sig[i:i+FrameSamples]))...)
	}
	if len(got) != len(sig) {
		t.Fatalf("len %d != %d", len(got), len(sig))
	}
	var sum float64
	for i := range sig {
		sum += math.Abs(float64(sig[i]) - float64(got[i]))
	}
	if mean := sum / float64(len(sig)); mean > 0.15*32767 {
		t.Fatalf("mean error %.0f too high", mean)
	}
}
