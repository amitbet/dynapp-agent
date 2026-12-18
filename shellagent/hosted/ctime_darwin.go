//go:build darwin

package hosted

import (
	"io/fs"
	"syscall"
)

// createdMs is the file's birth time on macOS.
func createdMs(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return st.Birthtimespec.Sec*1000 + st.Birthtimespec.Nsec/1e6
	}
	return info.ModTime().UnixMilli()
}
