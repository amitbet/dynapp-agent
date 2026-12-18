//go:build linux

package hosted

import (
	"io/fs"
	"syscall"
)

// createdMs is the inode change time on Linux, which has no portable birth
// time in stat.
func createdMs(info fs.FileInfo) int64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(st.Ctim.Sec)*1000 + int64(st.Ctim.Nsec)/1e6
	}
	return info.ModTime().UnixMilli()
}
