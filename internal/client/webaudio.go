package client

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"time"
)

// micSource adapts audio posted by the browser to the Source interface. When
// no audio is pending it yields silence so the capture loop keeps running and
// VAD/PTT state stays fresh.
type micSource struct{ ch chan []int16 }

func newMicSource() *micSource { return &micSource{ch: make(chan []int16, 25)} }

func (m *micSource) Next() ([]int16, bool) {
	select {
	case pcm := <-m.ch:
		return pcm, true
	case <-time.After(20 * time.Millisecond):
		return make([]int16, 960), true // 20 ms of silence at 48 kHz
	}
}

// Push queues browser audio, dropping it when the consumer falls behind so a
// slow session never blocks the HTTP handler.
func (m *micSource) Push(pcm []int16) {
	select {
	case m.ch <- pcm:
	default:
	}
}

// pcmFromBase64 decodes little-endian PCM16.
func pcmFromBase64(s string) ([]int16, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw)%2 != 0 {
		return nil, errors.New("pcm must be a non-empty even number of bytes")
	}
	out := make([]int16, len(raw)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(raw[2*i:]))
	}
	return out, nil
}

// webSink forwards received audio to every connected UI as base64 PCM16.
type webSink struct {
	b   *WebBridge
	url string
}

func (s webSink) Play(pcm []int16) {
	if len(pcm) == 0 {
		return
	}
	raw := make([]byte, 2*len(pcm))
	for i, v := range pcm {
		binary.LittleEndian.PutUint16(raw[2*i:], uint16(v))
	}
	s.b.Publish(map[string]any{"type": "audio", "url": s.url, "pcm": base64.StdEncoding.EncodeToString(raw)})
}
