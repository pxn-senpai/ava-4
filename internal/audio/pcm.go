package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// PCM16: raw little-endian int16. Baseline codec, no state, always available.
type PCM16 struct{}

func (p *PCM16) Name() string { return "pcm16" }

func (p *PCM16) Encode(pcm []int16) []byte {
	b := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(b[i*2:], uint16(s))
	}
	return b
}

func (p *PCM16) Decode(frame []byte) []int16 {
	out := make([]int16, len(frame)/2)
	for i := range out {
		out[i] = int16(binary.LittleEndian.Uint16(frame[i*2:]))
	}
	return out
}

// WAV helpers used by tests and the CLI.
func EncodeWAV(pcm []int16) []byte {
	var b bytes.Buffer
	data := len(pcm) * 2
	b.WriteString("RIFF")
	binary.Write(&b, binary.LittleEndian, uint32(36+data))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, binary.LittleEndian, uint32(16))
	binary.Write(&b, binary.LittleEndian, uint16(1)) // PCM
	binary.Write(&b, binary.LittleEndian, uint16(1)) // mono
	binary.Write(&b, binary.LittleEndian, uint32(SampleRate))
	binary.Write(&b, binary.LittleEndian, uint32(SampleRate*2))
	binary.Write(&b, binary.LittleEndian, uint16(2))
	binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	binary.Write(&b, binary.LittleEndian, uint32(data))
	for _, s := range pcm {
		binary.Write(&b, binary.LittleEndian, s)
	}
	return b.Bytes()
}

func DecodeWAV(b []byte) ([]int16, error) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, errors.New("not a WAV file")
	}
	i := 12
	for i+8 <= len(b) {
		id := string(b[i : i+4])
		sz := int(binary.LittleEndian.Uint32(b[i+4:]))
		body := b[i+8:]
		if sz > len(body) {
			sz = len(body)
		}
		if id == "data" {
			body = body[:sz]
			out := make([]int16, len(body)/2)
			for j := range out {
				out[j] = int16(binary.LittleEndian.Uint16(body[j*2:]))
			}
			return out, nil
		}
		i += 8 + sz + sz%2
	}
	return nil, errors.New("no data chunk")
}
