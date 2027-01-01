package hosted

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// paths returns both ends below the real paths of their opened parent
// folders. os.Root opened those folders, so they lie inside the mounts, and
// Windows does not let a folder that is open here be replaced.
func entryPaths(from, to *mountedEntry) (string, string, error) {
	source, err := finalPath(from.parent)
	if err != nil {
		return "", "", err
	}
	target, err := finalPath(to.parent)
	if err != nil {
		return "", "", err
	}
	return filepath.Join(source, from.base), filepath.Join(target, to.base), nil
}

func finalPath(folder *os.File) (string, error) {
	buffer := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetFinalPathNameByHandle(windows.Handle(folder.Fd()), &buffer[0], uint32(len(buffer)), 0)
	if err != nil {
		return "", err
	}
	if int(n) >= len(buffer) {
		return "", windows.ERROR_FILENAME_EXCED_RANGE
	}
	return windows.UTF16ToString(buffer[:n]), nil
}

func linkEntry(from, to *mountedEntry) error {
	source, target, err := entryPaths(from, to)
	if err != nil {
		return err
	}
	return os.Link(source, target)
}

func renameEntry(from, to *mountedEntry) error {
	source, target, err := entryPaths(from, to)
	if err != nil {
		return err
	}
	return os.Rename(source, target)
}

func crossDevice(err error) bool { return errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) }

func linkUnsupported(err error) bool {
	return errors.Is(err, windows.ERROR_NOT_SUPPORTED) || errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_TOO_MANY_LINKS)
}

func fileSystemSpace(folder *os.File) (free, total int64, err error) {
	name, err := finalPath(folder)
	if err != nil {
		return 0, 0, err
	}
	pointer, err := windows.UTF16PtrFromString(name + `\`)
	if err != nil {
		return 0, 0, err
	}
	var available, size, allFree uint64
	if err := windows.GetDiskFreeSpaceEx(pointer, &available, &size, &allFree); err != nil {
		return 0, 0, err
	}
	return int64(available), int64(size), nil
}
