//go:build !windows

package hosted

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// Both ends are named relative to their opened parent folders, so a folder
// swapped for a symlink after the check is never followed. Flag 0 links a
// symlink itself rather than its target.
func linkEntry(from, to *mountedEntry) error {
	return unix.Linkat(int(from.parent.Fd()), from.base, int(to.parent.Fd()), to.base, 0)
}

func renameEntry(from, to *mountedEntry) error {
	return unix.Renameat(int(from.parent.Fd()), from.base, int(to.parent.Fd()), to.base)
}

func crossDevice(err error) bool { return errors.Is(err, unix.EXDEV) }

func linkUnsupported(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) ||
		errors.Is(err, unix.EMLINK) || err == unix.EPERM // file systems without hard links
}

func fileSystemSpace(folder *os.File) (free, total int64, err error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(folder.Fd()), &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize), nil
}
