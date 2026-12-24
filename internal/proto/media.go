package proto

import (
	"encoding/binary"
	"errors"
)

// Media frame, UDP, little-endian:
//
//	0        version      uint8   (= Version)
//	1        kind         uint8   (1 = audio)
//	2..5     sender       uint32  (server-assigned media id)
//	6..9     channel      uint32
//	10..13   seq          uint32  (per sender, wraps)
//	14..17   ts           uint32  (48 kHz samples since start)
//	18..19   payload len  uint16
//	20..     payload      codec bytes
const (
	HeaderLen      = 20
	MediaKindAudio = 1
	MaxFrame       = 1400 // fits a typical path MTU with headroom
)

var ErrShort = errors.New("media: short frame")

type MediaHeader struct {
	Sender  uint32
	Channel uint32
	Seq     uint32
	TS      uint32
	Kind    uint8
	Payload []byte
}

func (h *MediaHeader) Marshal() []byte {
	b := make([]byte, HeaderLen+len(h.Payload))
	b[0] = Version
	b[1] = h.Kind
	binary.LittleEndian.PutUint32(b[2:], h.Sender)
	binary.LittleEndian.PutUint32(b[6:], h.Channel)
	binary.LittleEndian.PutUint32(b[10:], h.Seq)
	binary.LittleEndian.PutUint32(b[14:], h.TS)
	binary.LittleEndian.PutUint16(b[18:], uint16(len(h.Payload)))
	copy(b[HeaderLen:], h.Payload)
	return b
}

func ParseMedia(b []byte) (MediaHeader, error) {
	var h MediaHeader
	if len(b) < HeaderLen {
		return h, ErrShort
	}
	if b[0] != Version {
		return h, errors.New("media: version mismatch")
	}
	h.Kind = b[1]
	h.Sender = binary.LittleEndian.Uint32(b[2:])
	h.Channel = binary.LittleEndian.Uint32(b[6:])
	h.Seq = binary.LittleEndian.Uint32(b[10:])
	h.TS = binary.LittleEndian.Uint32(b[14:])
	n := int(binary.LittleEndian.Uint16(b[18:]))
	if len(b) < HeaderLen+n {
		return h, ErrShort
	}
	h.Payload = b[HeaderLen : HeaderLen+n]
	return h, nil
}

// JitterBuffer: fixed-capacity ordered buffer that drops late packets
// and reports gaps so the decoder can conceal them.
// Ceiling: no adaptive delay. Upgrade: measure interarrival variance
// and grow/shrink target depth.
type JitterBuffer struct {
	buf     [][]byte
	target  uint32 // expected next seq
	started bool
	depth   int
	size    int
}

func NewJitterBuffer(depth int) *JitterBuffer {
	if depth < 1 {
		depth = 2
	}
	return &JitterBuffer{buf: make([][]byte, depth+1), depth: depth, size: depth + 1}
}

// Push returns the frames now ready to play and how many were lost.
func (j *JitterBuffer) Push(seq uint32, payload []byte) (ready [][]byte, lost int) {
	if !j.started {
		j.started = true
		j.target = seq
	}
	if seqBefore(seq, j.target) {
		return nil, 0 // late: drop
	}
	slot := int(seq % uint32(j.size))
	// seq ahead of what we expect: fill gaps with nil up to depth
	for seqAhead(seq, j.target) > uint32(j.depth) {
		if p := j.buf[j.target%uint32(j.size)]; p != nil {
			ready = append(ready, p)
			j.buf[j.target%uint32(j.size)] = nil
		} else {
			lost++
		}
		j.target++
	}
	j.buf[slot] = payload
	for j.buf[j.target%uint32(j.size)] != nil {
		ready = append(ready, j.buf[j.target%uint32(j.size)])
		j.buf[j.target%uint32(j.size)] = nil
		j.target++
	}
	return ready, lost
}

// Flush forces out whatever is buffered (used on talk-spurt end).
func (j *JitterBuffer) Flush() [][]byte {
	var out [][]byte
	if !j.started {
		return out
	}
	for i := 0; i < j.size; i++ {
		if p := j.buf[j.target%uint32(j.size)]; p != nil {
			out = append(out, p)
		}
		j.buf[j.target%uint32(j.size)] = nil
		j.target++
	}
	return out
}

func seqBefore(a, b uint32) bool { return int32(a-b) < 0 }
func seqAhead(a, b uint32) uint32 {
	d := int32(a - b)
	if d < 0 {
		return 0
	}
	return uint32(d)
}
