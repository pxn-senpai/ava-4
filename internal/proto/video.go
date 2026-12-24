package proto

// Screen share rides the same sealed media path as audio under its own kind.
// A JPEG frame is split into fragments; each fragment is a normal MediaHeader
// whose payload is [index, count, bytes...] and whose Seq is the frame id.
// Ceiling: whole-frame reassembly in RAM, no FEC or keyframe requests, so one
// lost fragment drops that frame. Upgrade: a real video codec with NACK.
const (
	MediaKindVideo = 2
	VideoChunk     = 1100 // bytes of JPEG per fragment; fits MaxFrame sealed
	MaxVideoFrame  = 256 << 10
	maxVideoFrags  = 250
)

// SplitVideo breaks one JPEG frame into fragments. It returns nil for an
// empty or oversized frame. Each fragment gets its own Seq (frame<<8 | idx)
// so a per-sender replay window can tell fragments apart.
func SplitVideo(frame uint32, jpeg []byte) []MediaHeader {
	if len(jpeg) == 0 || len(jpeg) > MaxVideoFrame || frame > 0xFFFFFF {
		return nil
	}
	n := (len(jpeg) + VideoChunk - 1) / VideoChunk
	out := make([]MediaHeader, 0, n)
	for i := 0; i < n; i++ {
		lo := i * VideoChunk
		hi := lo + VideoChunk
		if hi > len(jpeg) {
			hi = len(jpeg)
		}
		p := make([]byte, 2, 2+hi-lo)
		p[0] = byte(i)
		p[1] = byte(n)
		p = append(p, jpeg[lo:hi]...)
		out = append(out, MediaHeader{
			Kind: MediaKindVideo, Seq: frame<<8 | uint32(i), TS: frame, Payload: p,
		})
	}
	return out
}

// VideoReassembler rebuilds one frame at a time. Out-of-order fragments of
// the current frame are accepted; a new frame id discards the partial one.
// Zero value is ready to use.
type VideoReassembler struct {
	frame uint32
	count int
	have  int
	size  int
	parts [][]byte
}

// Push feeds one video fragment. Fragments of one frame share TS (the frame
// id) and carry their index in payload[0]; Seq is per-fragment so a replay
// window can reject a duplicate fragment without dropping the whole frame.
// It returns the complete JPEG exactly once, when the last missing fragment
// arrives.
func (v *VideoReassembler) Push(h MediaHeader) ([]byte, bool) {
	if h.Kind != MediaKindVideo || len(h.Payload) < 3 {
		return nil, false
	}
	idx, count := int(h.Payload[0]), int(h.Payload[1])
	if count < 1 || count > maxVideoFrags || idx >= count {
		v.reset()
		return nil, false
	}
	data := h.Payload[2:]
	if len(data) == 0 || len(data) > VideoChunk {
		v.reset()
		return nil, false
	}
	if v.parts == nil || h.TS != v.frame || count != v.count {
		v.frame, v.count, v.have, v.size = h.TS, count, 0, 0
		v.parts = make([][]byte, count)
	}
	if v.parts[idx] != nil {
		return nil, false
	}
	if v.size+len(data) > MaxVideoFrame {
		v.reset()
		return nil, false
	}
	v.parts[idx] = append([]byte(nil), data...)
	v.have++
	v.size += len(data)
	if v.have < v.count {
		return nil, false
	}
	out := make([]byte, 0, v.size)
	for _, p := range v.parts {
		out = append(out, p...)
	}
	v.reset()
	return out, true
}

func (v *VideoReassembler) reset() {
	v.parts = nil
	v.count, v.have, v.size = 0, 0, 0
}
