package proto

// ReplayWindow rejects duplicated or long-stale sequence numbers per sender.
//
// Sliding bitmap: hi is the largest accepted seq, bits below it remember what
// was already seen within window size. Anything older than hi-size is refused.
// Notched by the jitter buffer's tolerance, so a packet the jitter buffer would
// drop anyway is not held against it.
type ReplayWindow struct {
	hi   uint32
	bits uint64
	size uint32
	init bool
}

// NewReplayWindow returns a window accepting seq within size of the highest
// seen value. size is clamped to [1, 64].
func NewReplayWindow(size uint32) *ReplayWindow {
	if size < 1 {
		size = 1
	}
	if size > 64 {
		size = 64
	}
	return &ReplayWindow{size: size}
}

// Accept reports whether seq is fresh, and records it when it is.
func (w *ReplayWindow) Accept(seq uint32) bool {
	if !w.init {
		w.init, w.hi, w.bits = true, seq, 1
		return true
	}
	if seq == w.hi {
		return false // exact duplicate
	}
	if seqBefore(seq, w.hi) {
		diff := w.hi - seq
		if diff >= w.size {
			return false // too old to tell apart from a replay
		}
		if w.bits&(1<<diff) != 0 {
			return false
		}
		w.bits |= 1 << diff
		return true
	}
	shift := seq - w.hi
	if shift >= w.size {
		w.bits = 0
	} else {
		w.bits <<= shift
	}
	w.hi = seq
	w.bits |= 1
	return true
}
