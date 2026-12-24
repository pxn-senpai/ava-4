package audio

import (
	"math"
	"sync"
)

// DSP chain for the capture path. Each stage is independent and toggleable
// from the client config. All operate on 20 ms frames of int16 mono 48 kHz.

// AGC: peak-tracking automatic gain with attack/release smoothing.
type AGC struct {
	gain    float64
	target  float64
	attack  float64
	release float64
	maxGain float64
	enabled bool
}

func NewAGC() *AGC {
	return &AGC{gain: 1, target: 0.25, attack: 0.5, release: 0.02, maxGain: 8, enabled: true}
}

func (a *AGC) SetEnabled(v bool) { a.enabled = v }
func (a *AGC) Enabled() bool     { return a.enabled }

func (a *AGC) Process(pcm []int16) {
	if !a.enabled || len(pcm) == 0 {
		return
	}
	peak := 0.0
	for _, s := range pcm {
		if v := math.Abs(float64(s)) / 32768; v > peak {
			peak = v
		}
	}
	if peak < 1e-4 { // silence: hold gain, decay slowly
		a.gain *= 1 - a.release
		return
	}
	desired := a.target / peak
	if desired > a.maxGain {
		desired = a.maxGain
	}
	// Attack fast when we need less gain, release slow when we need more.
	k := a.release
	if desired < a.gain {
		k = a.attack
	}
	a.gain += (desired - a.gain) * k
	for i, s := range pcm {
		v := float64(s) * a.gain
		if v > 32767 {
			v = 32767
		} else if v < -32768 {
			v = -32768
		}
		pcm[i] = int16(v)
	}
}

// NoiseSuppressor: tracks a per-frame noise floor and applies a soft gate
// (expander) plus a DC/rumble high-pass.
// Ceiling: broadband gate, not spectral subtraction. Upgrade: FFT-based
// Wiener filter if the noise is tonal.
type NoiseSuppressor struct {
	floor   float64
	hpPrev  float64
	hpPrevX float64
	gate    float64
	enabled bool
}

func NewNoiseSuppressor() *NoiseSuppressor {
	return &NoiseSuppressor{floor: 1e-3, gate: 1, enabled: true}
}

func (n *NoiseSuppressor) SetEnabled(v bool) { n.enabled = v }
func (n *NoiseSuppressor) Enabled() bool     { return n.enabled }

func (n *NoiseSuppressor) Process(pcm []int16) {
	if !n.enabled || len(pcm) == 0 {
		return
	}
	var sum float64
	for _, s := range pcm {
		sum += float64(s) * float64(s)
	}
	rms := math.Sqrt(sum/float64(len(pcm))) / 32768
	// Track the floor on the quiet side only, so speech doesn't raise it.
	if rms < n.floor {
		n.floor += (rms - n.floor) * 0.05
	} else {
		n.floor += (rms - n.floor) * 0.001
	}
	if n.floor < 1e-4 {
		n.floor = 1e-4
	}
	// Soft gate: open above 2x floor, close below 1.2x.
	t := 1.0
	switch {
	case rms > n.floor*2:
		t = 1
	case rms < n.floor*1.2:
		t = 0.15
	default:
		t = 0.15 + 0.85*(rms-n.floor*1.2)/(n.floor*0.8)
	}
	n.gate += (t - n.gate) * 0.3
	const a = 0.995 // ~80 Hz high-pass at 48 kHz
	for i, s := range pcm {
		x := float64(s)
		y := a * (n.hpPrev + x - n.hpPrevX)
		n.hpPrev, n.hpPrevX = y, x
		pcm[i] = int16(y * n.gate)
	}
}

// EchoCanceller: NLMS adaptive FIR on the far-end (playback) reference.
// Ceiling: 512 taps = ~10 ms tail, linear only. Upgrade: double-talk
// detection + partitioned block filter for real room echo.
type EchoCanceller struct {
	lk      sync.Mutex
	w       []float64
	hist    []float64
	ref     []int16
	mu      float64
	enabled bool
}

func NewEchoCanceller(taps int, mu float64) *EchoCanceller {
	return &EchoCanceller{
		w:       make([]float64, taps),
		hist:    make([]float64, taps),
		ref:     make([]int16, FrameSamples),
		mu:      mu,
		enabled: true,
	}
}

func (e *EchoCanceller) SetEnabled(v bool) {
	e.lk.Lock()
	defer e.lk.Unlock()
	e.enabled = v
}

func (e *EchoCanceller) Enabled() bool {
	e.lk.Lock()
	defer e.lk.Unlock()
	return e.enabled
}

// PushReference stores the last played frame.
func (e *EchoCanceller) PushReference(pcm []int16) {
	e.lk.Lock()
	defer e.lk.Unlock()
	n := copy(e.ref, pcm)
	for i := n; i < len(e.ref); i++ {
		e.ref[i] = 0
	}
}

func (e *EchoCanceller) Process(pcm []int16) {
	e.lk.Lock()
	defer e.lk.Unlock()
	if !e.enabled || len(pcm) == 0 {
		return
	}
	taps := len(e.w)
	for i := range pcm {
		x := float64(pcm[i])
		// Shift history, insert the reference sample aligned with i.
		copy(e.hist[1:], e.hist[:taps-1])
		e.hist[0] = float64(e.ref[i%len(e.ref)])
		var yhat float64
		for j, w := range e.w {
			yhat += w * e.hist[j]
		}
		resid := x - yhat
		norm := 1e-6
		for _, h := range e.hist {
			norm += h * h
		}
		for j := range e.w {
			e.w[j] += e.mu * resid * e.hist[j] / norm
		}
		if resid > 32767 {
			resid = 32767
		} else if resid < -32768 {
			resid = -32768
		}
		pcm[i] = int16(resid)
	}
}

// VAD: energy + zero-crossing, with hangover so words don't clip.
type VAD struct {
	hangover int
	open     bool
	thresh   float64
}

func NewVAD() *VAD { return &VAD{thresh: 0.01} }

func (v *VAD) Process(pcm []int16) bool {
	if len(pcm) == 0 {
		return false
	}
	var sum float64
	for _, s := range pcm {
		sum += float64(s) * float64(s)
	}
	rms := math.Sqrt(sum/float64(len(pcm))) / 32768
	if rms > v.thresh {
		v.hangover = 8 // 160 ms
	} else if v.hangover > 0 {
		v.hangover--
	}
	v.open = v.hangover > 0
	return v.open
}
