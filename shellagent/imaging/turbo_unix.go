//go:build (linux || darwin) && (amd64 || arm64) && !android

package imaging

import (
	"errors"
	"path/filepath"
	"runtime"

	"github.com/ebitengine/purego"
)

type turboSize = uint64

type turboJPEG struct {
	handle uintptr
	proc   map[string]uintptr
	// The functions with more than eight arguments go through typed
	// purego bindings: on darwin/arm64 stack arguments are packed at their
	// natural size, which SyscallN's 8-byte slots do not match.
	decompress func(handle, src uintptr, size uint64, dst uintptr, width, pitch, height, format, flags int32) int32
	compress   func(handle, src uintptr, width, pitch, height, format int32, dst, size uintptr, subsamp, quality, flags int32) int32
}

func turboLibraryName() string {
	if runtime.GOOS == "darwin" {
		return "libturbojpeg.dylib"
	}
	return "libturbojpeg.so"
}

func loadTurboJPEG(path string) (*turboJPEG, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("the TurboJPEG path must be absolute")
	}
	handle, err := purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return nil, err
	}
	lib := &turboJPEG{handle: handle, proc: map[string]uintptr{}}
	for _, name := range turboSymbols {
		pointer, err := purego.Dlsym(handle, name)
		if err != nil {
			_ = lib.close()
			return nil, err
		}
		lib.proc[name] = pointer
	}
	purego.RegisterFunc(&lib.decompress, lib.proc["tjDecompress2"])
	purego.RegisterFunc(&lib.compress, lib.proc["tjCompress2"])
	return lib, nil
}

func (lib *turboJPEG) close() error { return purego.Dlclose(lib.handle) }

//go:uintptrescapes
func (lib *turboJPEG) call(name string, args ...uintptr) uintptr {
	switch name {
	case "tjDecompress2":
		return uintptr(uint32(lib.decompress(args[0], args[1], uint64(args[2]), args[3], int32(args[4]), int32(args[5]), int32(args[6]), int32(args[7]), int32(args[8]))))
	case "tjCompress2":
		return uintptr(uint32(lib.compress(args[0], args[1], int32(args[2]), int32(args[3]), int32(args[4]), int32(args[5]), args[6], args[7], int32(args[8]), int32(args[9]), int32(args[10]))))
	}
	result, _, _ := purego.SyscallN(lib.proc[name], args...)
	return result
}
