package audio

// ADPCM: IMA/DVI 4-bit, ~4:1 compression, zero deps. Stateful predictor,
// so each direction needs its own instance.
type ADPCM struct {
	pred  int
	index int
}

var imaIndex = [16]int{-1, -1, -1, -1, 2, 4, 6, 8, -1, -1, -1, -1, 2, 4, 6, 8}
var imaStep = [89]int{
	7, 8, 9, 10, 11, 12, 13, 14, 16, 17, 19, 21, 23, 25, 28, 31, 34, 37, 41,
	45, 50, 55, 60, 66, 73, 80, 88, 97, 107, 118, 130, 143, 157, 173, 190, 209,
	230, 253, 279, 307, 337, 371, 408, 449, 494, 544, 598, 658, 724, 796, 876,
	963, 1060, 1166, 1282, 1411, 1552, 1707, 1878, 2066, 2272, 2499, 2749, 3024,
	3327, 3660, 4026, 4428, 4871, 5358, 5894, 6484, 7132, 7845, 8630, 9493,
	10442, 11487, 12635, 13899, 15289, 16818, 18500, 20350, 22385, 24623, 27086,
	29794, 32767,
}

func NewADPCM() *ADPCM { return &ADPCM{} }

func (a *ADPCM) Name() string { return "adpcm" }

func (a *ADPCM) encodeSample(s int16) byte {
	step := imaStep[a.index]
	diff := int(s) - a.pred
	sign := byte(0)
	if diff < 0 {
		sign = 8
		diff = -diff
	}
	delta := diff / step
	if delta > 7 {
		delta = 7
	}
	// Reconstruct exactly like the decoder so states stay in sync.
	vpdiff := step >> 3
	if delta&4 != 0 {
		vpdiff += step
	}
	if delta&2 != 0 {
		vpdiff += step >> 1
	}
	if delta&1 != 0 {
		vpdiff += step >> 2
	}
	if sign != 0 {
		a.pred -= vpdiff
	} else {
		a.pred += vpdiff
	}
	if a.pred > 32767 {
		a.pred = 32767
	} else if a.pred < -32768 {
		a.pred = -32768
	}
	a.index += imaIndex[delta]
	if a.index < 0 {
		a.index = 0
	} else if a.index > 88 {
		a.index = 88
	}
	return sign | byte(delta)
}

func (a *ADPCM) decodeSample(n byte) int16 {
	step := imaStep[a.index]
	delta := int(n & 7)
	vpdiff := step >> 3
	if delta&4 != 0 {
		vpdiff += step
	}
	if delta&2 != 0 {
		vpdiff += step >> 1
	}
	if delta&1 != 0 {
		vpdiff += step >> 2
	}
	if n&8 != 0 {
		a.pred -= vpdiff
	} else {
		a.pred += vpdiff
	}
	if a.pred > 32767 {
		a.pred = 32767
	} else if a.pred < -32768 {
		a.pred = -32768
	}
	a.index += imaIndex[delta]
	if a.index < 0 {
		a.index = 0
	} else if a.index > 88 {
		a.index = 88
	}
	return int16(a.pred)
}

// Encode packs two samples per byte, low nibble first.
func (a *ADPCM) Encode(pcm []int16) []byte {
	out := make([]byte, (len(pcm)+1)/2)
	for i := 0; i < len(pcm); i += 2 {
		lo := a.encodeSample(pcm[i])
		hi := byte(0)
		if i+1 < len(pcm) {
			hi = a.encodeSample(pcm[i+1])
		}
		out[i/2] = lo | hi<<4
	}
	return out
}

func (a *ADPCM) Decode(frame []byte) []int16 {
	out := make([]int16, 0, len(frame)*2)
	for _, b := range frame {
		out = append(out, a.decodeSample(b&0x0f), a.decodeSample(b>>4))
	}
	return out
}
