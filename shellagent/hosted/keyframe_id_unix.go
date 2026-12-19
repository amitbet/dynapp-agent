//go:build !windows

package hosted

import (
	"fmt"
	"os"
	"syscall"
)

func keyframeID(_ *os.File, info os.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
	}
	return ""
}
