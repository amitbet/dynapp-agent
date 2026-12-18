//go:build windows

package hosted

import (
	"io/fs"
	"syscall"
)

// createdMs is the file's creation time on Windows.
func createdMs(info fs.FileInfo) int64 {
	if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
		return data.CreationTime.Nanoseconds() / 1e6
	}
	return info.ModTime().UnixMilli()
}
