package server_test

// End-to-end: two speakers transmit, a third client records and must end
// up with one WAV per speaker plus a mix, with no cross-bleed.

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tsopen/internal/audio"
	"tsopen/internal/client"
)

func TestRecordingSplitsSpeakers(t *testing.T) {
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rec := &client.WAVSink{}
	rec.SplitPerPeer()
	recorder := newClient(t, url, "rec", 2, rec)
	alice := newClient(t, url, "alice", 2, &client.DiscardSink{})
	bob := newClient(t, url, "bob", 2, &client.DiscardSink{})
	go recorder.Connect(ctx)
	go alice.Connect(ctx)
	go bob.Connect(ctx)

	for name, s := range map[string]*client.Session{"alice": alice, "bob": bob, "rec": recorder} {
		select {
		case <-s.Ready():
		case <-time.After(5 * time.Second):
			t.Fatalf("%s never joined", name)
		}
	}

	// Capture can only start once login assigned a media ID.
	// Distinct tones keep the two recordings distinguishable after AGC.
	tones := map[string]float64{"alice": 300, "bob": 1500}
	for s, name := range map[*client.Session]string{alice: "alice", bob: "bob"} {
		src, err := client.OpenWAV(toneWAV(t, 8000, tones[name]))
		if err != nil {
			t.Fatal(err)
		}
		s.SetSource(src)
		go s.StartCapture(ctx)
	}

	// Give both speakers time to be heard, then stop capturing.
	time.Sleep(3 * time.Second)
	if r, _ := recorder.Stats(); r == 0 {
		t.Fatal("recorder received no media at all")
	}

	_, members, _, _ := recorder.Snapshot()
	for _, m := range members {
		if m.MediaID != 0 && m.Name != "" {
			rec.Name(m.MediaID, m.Name)
		}
	}

	dir := t.TempDir()
	files, err := rec.WriteDir(dir)
	if err != nil {
		t.Fatalf("WriteDir: %v", err)
	}
	if len(files) < 3 {
		t.Fatalf("recorded %d files, want mix + 2 speakers: %v", len(files), files)
	}

	// Each per-speaker file must carry its own tone, not the other one.
	perSpeaker := 0
	for _, f := range files {
		if filepath.Base(f) == "mix.wav" {
			continue
		}
		pcm := readWAV(t, f)
		if len(pcm) == 0 {
			continue
		}
		perSpeaker++
		want, other := tones["alice"], tones["bob"]
		if strings.Contains(filepath.Base(f), "bob") {
			want, other = tones["bob"], tones["alice"]
		}
		got := dominantFreq(pcm)
		if math.Abs(got-want) > math.Abs(got-other) {
			t.Fatalf("%s dominant freq %.0f Hz, want %0.f Hz (bled from the other speaker)",
				filepath.Base(f), got, want)
		}
	}
	if perSpeaker < 2 {
		t.Fatalf("only %d speakers captured, want 2: %v", perSpeaker, files)
	}
}

// toneWAV writes a 2 s WAV holding a pure tone at hz.
func toneWAV(t *testing.T, amp, hz float64) string {
	t.Helper()
	n := audio.SampleRate * 2
	pcm := make([]int16, n)
	for i := range pcm {
		pcm[i] = int16(amp * math.Sin(2*math.Pi*hz*float64(i)/audio.SampleRate))
	}
	path := filepath.Join(t.TempDir(), "tone.wav")
	if err := os.WriteFile(path, audio.EncodeWAV(pcm), 0644); err != nil {
		t.Fatal(err)
	}
	return path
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

// dominantFreq returns the strongest non-DC frequency bin of pcm in Hz,
// searched on the last second so startup silence does not dilute it.
func dominantFreq(pcm []int16) float64 {
	if len(pcm) > audio.SampleRate {
		pcm = pcm[len(pcm)-audio.SampleRate:]
	}
	best, bestHz := 0.0, 0.0
	for hz := 100.0; hz <= 3000; hz += 20 {
		var re, im float64
		for i, s := range pcm {
			ph := 2 * math.Pi * hz * float64(i) / audio.SampleRate
			re += float64(s) * math.Cos(ph)
			im += float64(s) * math.Sin(ph)
		}
		if m := re*re + im*im; m > best {
			best, bestHz = m, hz
		}
	}
	return bestHz
}
