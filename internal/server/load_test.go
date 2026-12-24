package server_test

// Load smoke test: many clients, two channels, every client transmitting.
// It checks the relay stays honest under fan-out (most frames delivered) and
// that a session does not leak unbounded memory.

import (
	"context"
	"math"
	"runtime"
	"sync"
	"testing"
	"time"

	"tsopen/internal/audio"
	"tsopen/internal/client"
)

func TestLoadFanOut(t *testing.T) {
	const (
		// Must stay under authBurst (10): every client logs in from 127.0.0.1.
		clients = 10
		seconds = 4
	)
	_, hs, _ := testServer(t)
	url := wsURL(hs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	sessions := make([]*client.Session, clients)
	ready := make([]chan struct{}, clients)

	for i := 0; i < clients; i++ {
		s := newClient(t, url, "load"+string(rune('a'+i)), 1+i%2, &client.DiscardSink{})
		sessions[i] = s
		ready[i] = make(chan struct{})
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			go sessions[i].Connect(ctx)
			select {
			case <-sessions[i].Ready():
			case <-time.After(10 * time.Second):
				t.Errorf("client %d never joined", i)
				return
			}
			close(ready[i])
			src := &silenceSource{}
			sessions[i].SetSource(src)
			go sessions[i].StartCapture(ctx)
		}(i)
	}

	for i := range ready {
		select {
		case <-ready[i]:
		case <-time.After(12 * time.Second):
			t.Fatalf("client %d not ready", i)
		}
	}

	time.Sleep(seconds * time.Second)

	var totalRecv, totalLost uint64
	alive := 0
	for _, s := range sessions {
		if s == nil {
			continue
		}
		r, l := s.Stats()
		totalRecv += r
		totalLost += l
		if r > 0 {
			alive++
		}
	}

	// Every client transmits and hears the others in its channel:
	// listeners * (listeners-1) * frames * seconds, summed per channel.
	var want float64
	for _, n := range []int{clients / 2, clients / 2} {
		want += float64(n * (n - 1) * 50 * seconds)
	}
	got := float64(totalRecv)
	ratio := got / want
	t.Logf("recv=%d lost=%d ratio=%.2f alive=%d/%d", totalRecv, totalLost, ratio, alive, clients)

	if alive < clients {
		t.Fatalf("only %d/%d clients received audio", alive, clients)
	}
	// Fan-out over loopback UDP; allow real-world loss but not collapse.
	if ratio < 0.60 {
		t.Fatalf("delivery ratio %.2f below 0.60 (recv=%d want~%.0f)", ratio, totalRecv, want)
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	t.Logf("heap=%.1f MiB", float64(ms.HeapAlloc)/(1<<20))
	if ms.HeapAlloc > 256<<20 {
		t.Fatalf("heap grew to %.0f MiB with %d clients", float64(ms.HeapAlloc)/(1<<20), clients)
	}

	cancel()
	wg.Wait()
}

// silenceSource emits frames at the capture rate without any file I/O.
// The capture loop paces itself, so Next only has to hand out audio.
type silenceSource struct {
	frame []int16
	dead  bool
	at    time.Time
}

func (s *silenceSource) Next() ([]int16, bool) {
	if s.frame == nil {
		// A real tone, not silence: VAD drops silent frames entirely.
		s.frame = make([]int16, audio.FrameSamples)
		for i := range s.frame {
			s.frame[i] = int16(6000 * math.Sin(2*math.Pi*440*float64(i)/audio.SampleRate))
		}
		s.at = time.Now()
	}
	if s.dead {
		return nil, false
	}
	next := s.at.Add(20 * time.Millisecond)
	if d := time.Until(next); d > 0 {
		time.Sleep(d)
	}
	s.at = next
	return s.frame, true
}
