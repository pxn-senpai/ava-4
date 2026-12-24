//go:build !(cgo && opus)

package audio

import "fmt"

const opusAvailable = false

func newOpus() (Codec, error) {
	return nil, fmt.Errorf("opus not compiled in: build with -tags opus and libopus installed")
}
