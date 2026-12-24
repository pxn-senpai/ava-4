package client

// Device I/O. Ceiling: file-based I/O only (WAV in / WAV out), which is
// enough for tests, batch transcription and a CLI loop. Upgrade path:
// add portaudio or ALSA behind the same Source/Sink interfaces for live
// mic/speaker on the desktop.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"tsopen/internal/audio"
)

// WAVSource reads a mono 48 kHz PCM16 WAV file, one 20 ms frame at a time.
type WAVSource struct {
	pcm []int16
	pos int
}

func OpenWAV(path string) (*WAVSource, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	pcm, err := audio.DecodeWAV(b)
	if err != nil {
		return nil, err
	}
	return &WAVSource{pcm: pcm}, nil
}

func (w *WAVSource) Next() ([]int16, bool) {
	if w.pos >= len(w.pcm) {
		return nil, false
	}
	end := w.pos + audio.FrameSamples
	if end > len(w.pcm) {
		end = len(w.pcm)
	}
	f := w.pcm[w.pos:end]
	w.pos = end
	return f, true
}

// WAVSink appends every played frame to a buffer and writes it on Close.
// When per-peer split is on, frames are also buffered under the sender's
// media ID so a session recording can be cut into one WAV per speaker.
// Ceiling: whole thing lives in RAM; fine for minutes, not hours.
type WAVSink struct {
	pcm   []int16
	split bool
	mu    sync.Mutex
	peers map[uint32][]int16
	names map[uint32]string
}

func (w *WAVSink) Play(pcm []int16) {
	w.mu.Lock()
	w.pcm = append(w.pcm, pcm...)
	w.mu.Unlock()
}

func (w *WAVSink) PlayPeer(id uint32, pcm []int16) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.pcm = append(w.pcm, pcm...)
	if w.split {
		if w.peers == nil {
			w.peers = make(map[uint32][]int16)
		}
		w.peers[id] = append(w.peers[id], pcm...)
	}
}

// SplitPerPeer turns on per-speaker buffering for later WriteDir calls.
func (w *WAVSink) SplitPerPeer() {
	w.mu.Lock()
	w.split = true
	w.mu.Unlock()
}

// Name records a display name for a media ID, used as the file stem.
func (w *WAVSink) Name(id uint32, name string) {
	w.mu.Lock()
	if w.names == nil {
		w.names = make(map[uint32]string)
	}
	w.names[id] = name
	w.mu.Unlock()
}

func (w *WAVSink) Write(path string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return os.WriteFile(path, audio.EncodeWAV(w.pcm), 0644)
}

// WriteDir writes the mixed buffer to dir/mix.wav and one file per speaker
// named <peer>.wav (or <name>-<peer>.wav when a name was recorded).
func (w *WAVSink) WriteDir(dir string) ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	var out []string
	mix := filepath.Join(dir, "mix.wav")
	if err := os.WriteFile(mix, audio.EncodeWAV(w.pcm), 0644); err != nil {
		return nil, err
	}
	out = append(out, mix)
	for id, pcm := range w.peers {
		stem := fmt.Sprintf("peer-%d", id)
		if n := w.names[id]; n != "" {
			stem = safeStem(n) + "-" + fmt.Sprint(id)
		}
		p := filepath.Join(dir, stem+".wav")
		if err := os.WriteFile(p, audio.EncodeWAV(pcm), 0644); err != nil {
			return out, err
		}
		out = append(out, p)
	}
	return out, nil
}

// safeStem keeps file names to a boring, portable subset.
func safeStem(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "peer"
	}
	return b.String()
}

// RawSink streams raw PCM16 to an io.Writer (e.g. stdout piped to aplay).
type RawSink struct{ W io.Writer }

func (r *RawSink) Play(pcm []int16) {
	b := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(s))
	}
	r.W.Write(b)
}

// ToneSource synthesizes speech-like bursts (sine + noise envelope) for
// tests and for mic-less demos: it "talks" 1 s, then is silent 0.5 s.
type ToneSource struct {
	rate  int
	phase float64
	n     int
	total int
	freq  float64
}

func NewToneSource(freq float64, seconds float64) *ToneSource {
	total := int(seconds * audio.SampleRate)
	return &ToneSource{rate: audio.SampleRate, freq: freq, total: total}
}

func (t *ToneSource) Next() ([]int16, bool) {
	if t.n >= t.total {
		return nil, false
	}
	out := make([]int16, audio.FrameSamples)
	for i := range out {
		// 1 s on, 0.5 s off envelope
		pos := float64(t.n+i) / audio.SampleRate
		env := 0.0
		if p := pos - float64(int(pos/1.5))*1.5; p < 1.0 {
			env = 0.5
		}
		t.phase += 2 * 3.141592653589793 * t.freq / float64(t.rate)
		out[i] = int16(env * 20000 * sinApprox(t.phase))
	}
	t.n += audio.FrameSamples
	return out, true
}

// sinApprox: Bhaskara-style polynomial, ~0.2% error, no math import in
// the hot loop.
func sinApprox(x float64) float64 {
	const pi = 3.141592653589793
	x = x - 2*pi*float64(int(x/(2*pi)))
	if x > pi {
		x -= 2 * pi
	}
	// 4x(1-x) parabola on [-1,1] mapped from [-pi,pi]
	y := x / pi
	return 4 * y * (1 - abs(y)) * 1.27
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}

// DiscardSink counts frames without storing them.
type DiscardSink struct{ N int }

func (d *DiscardSink) Play(pcm []int16) { d.N++ }

// Recorder keeps one buffer per speaker so a session can be split into
// per-user WAV files. Frames arrive on the session's receive path, hence
// the mutex.
type Recorder struct {
	// Name resolves a media id to a label; nil falls back to "peer-N".
	Name func(mediaID uint32) string

	mu     sync.Mutex
	frames map[uint32][]int16
}

func (r *Recorder) Play(pcm []int16) { r.PlayPeer(0, pcm) }

func (r *Recorder) PlayPeer(id uint32, pcm []int16) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frames == nil {
		r.frames = map[uint32][]int16{}
	}
	r.frames[id] = append(r.frames[id], pcm...)
}

// Write dumps every speaker to dir and returns the files written, plus
// how many samples each holds.
func (r *Recorder) Write(dir string) (map[string]int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	out := make(map[string]int, len(r.frames))
	for id, pcm := range r.frames {
		if len(pcm) == 0 {
			continue
		}
		label := fmt.Sprintf("peer-%d", id)
		if r.Name != nil {
			if n := r.Name(id); n != "" {
				label = n
			}
		}
		path := filepath.Join(dir, safeName(label)+".wav")
		if err := os.WriteFile(path, audio.EncodeWAV(pcm), 0644); err != nil {
			return out, err
		}
		out[path] = len(pcm)
	}
	return out, nil
}

// safeName keeps a display name usable as a file name.
func safeName(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
			b.WriteRune(c)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "peer"
	}
	return b.String()
}

// EOF sentinel for file pipelines.
var ErrNoAudio = errors.New("no audio device: pass a WAV file or use the browser UI")
