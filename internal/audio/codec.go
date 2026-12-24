// Package audio: codec registry + WAV I/O.
package audio

import "fmt"

// FrameSamples is 20 ms at 48 kHz mono.
const (
	SampleRate   = 48000
	FrameSamples = 960
)

// Codec is stateful: one instance per direction of one stream.
type Codec interface {
	Name() string
	Encode(pcm []int16) []byte
	Decode(frame []byte) []int16
}

// New returns a fresh codec instance, or error if unknown.
func New(name string) (Codec, error) {
	switch name {
	case "pcm16":
		return &PCM16{}, nil
	case "adpcm":
		return NewADPCM(), nil
	case "opus":
		return newOpus()
	}
	return nil, fmt.Errorf("unknown codec %q", name)
}

// Names lists codecs compiled into this binary.
func Names() []string {
	n := []string{"pcm16", "adpcm"}
	if opusAvailable {
		n = append(n, "opus")
	}
	return n
}
