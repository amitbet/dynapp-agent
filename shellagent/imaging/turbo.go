//go:build (windows || linux || darwin) && (amd64 || arm64) && !android

package imaging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"
)

// TurboJPEG through purego (no cgo). Only an absolute, application-owned
// library beside the agent executable is loaded; PATH, the working
// directory and system copies are never searched.

const (
	turboPixelRGBA   = 7 // TJPF_RGBA
	turboSubsamp420  = 2 // TJSAMP_420
	turboCMYK        = 3 // TJCS_CMYK
	turboYCCK        = 4 // TJCS_YCCK
	turboMemoryLimit = 192 << 20
	turboMaxOutput   = 32 << 20
	// turboBenignWarning is the one recoverable warning accepted: some
	// cameras write it, and the decoded pixels match Go's.
	turboBenignWarning = "Invalid SOS parameters for sequential JPEG"
)

var (
	turboOnce     sync.Once
	turboDefault  *turboJPEG
	turboSymbols  = []string{"tjInitDecompress", "tjInitCompress", "tjDestroy", "tjDecompressHeader3", "tjGetScalingFactors", "tjDecompress2", "tjCompress2", "tjFree", "tjGetErrorCode", "tjGetErrorStr2"}
	errTurboFails = errors.New("turbojpeg fallback")
)

// TurboJPEGLibraryName is the file name looked up beside the executable.
func TurboJPEGLibraryName() string { return turboLibraryName() }

func defaultTurboJPEG() *turboJPEG {
	turboOnce.Do(func() {
		exe, err := os.Executable()
		if err == nil {
			exe, err = filepath.EvalSymlinks(exe)
		}
		if err == nil {
			turboDefault, _ = loadTurboJPEG(filepath.Join(filepath.Dir(exe), turboLibraryName()))
		}
	})
	return turboDefault
}

// resize is the JPEG fast path: a scaled DCT decode to the smallest size at
// least as large as the target, a final CatmullRom resize, orientation and
// a TurboJPEG encode. Any failure returns an error and the caller uses Go.
func (lib *turboJPEG) resize(ctx context.Context, data []byte, orientation int, options Options, outputJPEG bool) (*Result, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(data) < 4 || len(data) > MaxInputBytes {
		return nil, errTurboFails
	}
	decoded, err := lib.decodeScaled(ctx, data, orientation, options)
	if err != nil {
		return nil, err
	}
	scaled := fit(decoded, orientation, options.MaxWidth, options.MaxHeight, true)
	oriented := Orient(scaled, orientation)
	bounds := oriented.Bounds()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !outputJPEG {
		encoded, mime, err := encodeGo(oriented, options.Quality, false)
		if err != nil {
			return nil, err
		}
		return &Result{Data: encoded, Width: bounds.Dx(), Height: bounds.Dy(), Mime: mime, Decoder: "turbojpeg"}, nil
	}
	encoded, err := lib.encode(oriented, options.Quality)
	if err != nil {
		return nil, err
	}
	return &Result{Data: encoded, Width: bounds.Dx(), Height: bounds.Dy(), Mime: "image/jpeg", Decoder: "turbojpeg"}, nil
}

func (lib *turboJPEG) decodeScaled(ctx context.Context, data []byte, orientation int, options Options) (*image.NRGBA, error) {
	handle := lib.call("tjInitDecompress")
	if handle == 0 {
		return nil, errTurboFails
	}
	defer lib.call("tjDestroy", handle)
	var w, h, subsampling, colorspace int32
	code := lib.call("tjDecompressHeader3", handle, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)),
		uintptr(unsafe.Pointer(&w)), uintptr(unsafe.Pointer(&h)), uintptr(unsafe.Pointer(&subsampling)), uintptr(unsafe.Pointer(&colorspace)))
	runtime.KeepAlive(data)
	if int32(code) != 0 || w < 1 || h < 1 || int64(w) > options.MaxPixels/int64(h) {
		return nil, errTurboFails
	}
	// CMYK/YCCK keep Go's color handling.
	if colorspace == turboCMYK || colorspace == turboYCCK {
		return nil, errTurboFails
	}
	maxWidth, maxHeight := options.MaxWidth, options.MaxHeight
	if swapsAxes(orientation) {
		maxWidth, maxHeight = maxHeight, maxWidth
	}
	desiredW, desiredH := FitWithin(int(w), int(h), maxWidth, maxHeight)
	dw, dh := int(w), int(h)
	var count int32
	pointer := lib.call("tjGetScalingFactors", uintptr(unsafe.Pointer(&count)))
	if pointer == 0 || count < 1 || count > 64 {
		return nil, errTurboFails
	}
	type factor struct{ Num, Den int32 }
	// The table is native memory Go never moves; reinterpret the address
	// without uintptr arithmetic.
	factors := unsafe.Slice((*factor)(*(*unsafe.Pointer)(unsafe.Pointer(&pointer))), int(count))
	for _, f := range factors {
		if f.Num < 1 || f.Den < 1 || f.Num > 16 || f.Den > 16 {
			continue
		}
		sw := (int(w)*int(f.Num) + int(f.Den) - 1) / int(f.Den)
		sh := (int(h)*int(f.Num) + int(f.Den) - 1) / int(f.Den)
		if sw >= desiredW && sh >= desiredH && sw*sh < dw*dh {
			dw, dh = sw, sh
		}
	}
	// Native allocations sit outside GOMEMLIMIT: refuse large working sets
	// (a conservative progressive 4:4:4 coefficient estimate plus buffers).
	working := int64(len(data)) + int64(w)*int64(h)*6 + int64(dw)*int64(dh)*8 + int64(desiredW)*int64(desiredH)*16
	if working > turboMemoryLimit {
		return nil, errTurboFails
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	decoded := image.NewNRGBA(image.Rect(0, 0, dw, dh))
	code = lib.call("tjDecompress2", handle, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), uintptr(unsafe.Pointer(&decoded.Pix[0])),
		uintptr(dw), uintptr(decoded.Stride), uintptr(dh), turboPixelRGBA, 0)
	runtime.KeepAlive(data)
	runtime.KeepAlive(decoded)
	if int32(code) != 0 {
		if lib.call("tjGetErrorCode", handle) != 0 {
			return nil, errTurboFails
		}
		if message := turboString(lib.call("tjGetErrorStr2", handle)); message != turboBenignWarning {
			return nil, fmt.Errorf("%w: %s", errTurboFails, message)
		}
	}
	return decoded, nil
}

func (lib *turboJPEG) encode(img *image.NRGBA, quality int) ([]byte, error) {
	compressor := lib.call("tjInitCompress")
	if compressor == 0 {
		return nil, errTurboFails
	}
	defer lib.call("tjDestroy", compressor)
	var output unsafe.Pointer
	// C unsigned long is 32-bit on Windows and 64-bit on the Unix targets.
	var size turboSize
	bounds := img.Bounds()
	code := lib.call("tjCompress2", compressor, uintptr(unsafe.Pointer(&img.Pix[0])), uintptr(bounds.Dx()), uintptr(img.Stride), uintptr(bounds.Dy()),
		turboPixelRGBA, uintptr(unsafe.Pointer(&output)), uintptr(unsafe.Pointer(&size)), turboSubsamp420, uintptr(quality), 0)
	runtime.KeepAlive(img)
	if output != nil {
		defer lib.call("tjFree", uintptr(output))
	}
	if int32(code) != 0 || output == nil || size < 4 || size > turboMaxOutput {
		return nil, errTurboFails
	}
	return bytes.Clone(unsafe.Slice((*byte)(output), int(size))), nil
}

func turboString(address uintptr) string {
	if address == 0 {
		return ""
	}
	pointer := *(*unsafe.Pointer)(unsafe.Pointer(&address))
	message := make([]byte, 0, 128)
	for i := 0; i < 4096; i++ {
		b := *(*byte)(unsafe.Add(pointer, i))
		if b == 0 {
			break
		}
		message = append(message, b)
	}
	return string(message)
}
