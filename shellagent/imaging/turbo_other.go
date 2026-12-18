//go:build !((windows || linux || darwin) && (amd64 || arm64) && !android)

package imaging

import (
	"context"
	"errors"
)

type turboJPEG struct{}

func defaultTurboJPEG() *turboJPEG { return nil }

// TurboJPEGLibraryName is empty where the fast path is not supported.
func TurboJPEGLibraryName() string { return "" }

func loadTurboJPEG(string) (*turboJPEG, error) {
	return nil, errors.New("TurboJPEG is not supported on this platform")
}

func (*turboJPEG) resize(context.Context, []byte, int, Options, bool) (*Result, error) {
	return nil, errors.New("TurboJPEG is not supported on this platform")
}
