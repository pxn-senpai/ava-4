//go:build cgo && opus

package audio

/*
#cgo pkg-config: opus
#include <opus.h>
#include <stdlib.h>

static OpusEncoder* ts_enc_new(int rate, int ch, int app, int* err) {
	return opus_encoder_create(rate, ch, app, err);
}
static OpusDecoder* ts_dec_new(int rate, int ch, int* err) {
	return opus_decoder_create(rate, ch, err);
}
static int ts_enc(OpusEncoder* e, const short* pcm, int n, unsigned char* out, int max) {
	return opus_encode(e, pcm, n, out, max);
}
static int ts_dec(OpusDecoder* d, const unsigned char* in, int len, short* out, int max) {
	return opus_decode(d, in, len, out, max, 0);
}
*/
import "C"

import (
	"errors"
	"fmt"
	"unsafe"
)

const opusAvailable = true

type opusCodec struct {
	enc *C.OpusEncoder
	dec *C.OpusDecoder
}

func newOpus() (Codec, error) {
	if C.opus_get_version_string() == nil {
		return nil, errors.New("libopus missing")
	}
	var err C.int
	enc := C.ts_enc_new(C.int(SampleRate), 1, C.OPUS_APPLICATION_VOIP, &err)
	if enc == nil || err != 0 {
		return nil, fmt.Errorf("opus encoder: %d", int(err))
	}
	dec := C.ts_dec_new(C.int(SampleRate), 1, &err)
	if dec == nil || err != 0 {
		return nil, fmt.Errorf("opus decoder: %d", int(err))
	}
	return &opusCodec{enc: enc, dec: dec}, nil
}

func (o *opusCodec) Name() string { return "opus" }

func (o *opusCodec) Encode(pcm []int16) []byte {
	out := make([]byte, 1275)
	n := C.ts_enc(o.enc, (*C.short)(unsafe.Pointer(&pcm[0])), C.int(len(pcm)),
		(*C.uchar)(unsafe.Pointer(&out[0])), C.int(len(out)))
	if n < 0 {
		return nil
	}
	return out[:n]
}

func (o *opusCodec) Decode(frame []byte) []int16 {
	out := make([]int16, FrameSamples)
	if len(frame) == 0 {
		return out
	}
	n := C.ts_dec(o.dec, (*C.uchar)(unsafe.Pointer(&frame[0])), C.int(len(frame)),
		(*C.short)(unsafe.Pointer(&out[0])), C.int(len(out)))
	if n < 0 {
		return out
	}
	return out[:n]
}
