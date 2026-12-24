package client

import (
	"os"
	"path/filepath"
	"testing"

	"tsopen/internal/audio"
)

// A per-speaker recording must keep speakers apart and keep the mix intact.
func TestWAVSinkSplitsPerSpeaker(t *testing.T) {
	s := &WAVSink{}
	s.SplitPerPeer()

	a := make([]int16, audio.FrameSamples)
	b := make([]int16, audio.FrameSamples)
	for i := range a {
		a[i] = 1000
		b[i] = -1000
	}
	s.PlayPeer(7, a)
	s.PlayPeer(9, b)
	s.PlayPeer(7, a)
	s.Name(7, "ali ce") // unsafe chars must be scrubbed
	s.Name(9, "bob")

	dir := t.TempDir()
	files, err := s.WriteDir(dir)
	if err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("got %d files, want 3 (mix + 2 speakers): %v", len(files), files)
	}

	mix := readWAV(t, filepath.Join(dir, "mix.wav"))
	if len(mix) != 3*audio.FrameSamples {
		t.Fatalf("mix has %d samples, want %d", len(mix), 3*audio.FrameSamples)
	}

	alice := readWAV(t, filepath.Join(dir, "ali_ce-7.wav"))
	if len(alice) != 2*audio.FrameSamples {
		t.Fatalf("alice has %d samples, want %d", len(alice), 2*audio.FrameSamples)
	}
	for i, v := range alice {
		if v != 1000 {
			t.Fatalf("alice sample %d = %d, want 1000 (no bleed from bob)", i, v)
		}
	}

	bob := readWAV(t, filepath.Join(dir, "bob-9.wav"))
	if len(bob) != audio.FrameSamples {
		t.Fatalf("bob has %d samples, want %d", len(bob), audio.FrameSamples)
	}
	for i, v := range bob {
		if v != -1000 {
			t.Fatalf("bob sample %d = %d, want -1000", i, v)
		}
	}
}

// Without the split flag the sink behaves exactly as before.
func TestWAVSinkWithoutSplitWritesOnlyMix(t *testing.T) {
	s := &WAVSink{}
	frame := make([]int16, audio.FrameSamples)
	s.PlayPeer(1, frame)
	s.PlayPeer(2, frame)

	dir := t.TempDir()
	files, err := s.WriteDir(dir)
	if err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	if len(files) != 1 {
		t.Fatalf("got %d files, want 1: %v", len(files), files)
	}
	if _, err := os.Stat(filepath.Join(dir, "mix.wav")); err != nil {
		t.Fatalf("mix.wav missing: %v", err)
	}
}

func readWAV(t *testing.T, path string) []int16 {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	pcm, err := audio.DecodeWAV(b)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return pcm
}
