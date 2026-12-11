package fs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var copyFileW = windows.NewLazySystemDLL("kernel32.dll").NewProc("CopyFileW")

type moveEntry struct {
	path string
	info windows.ByHandleFileInformation
}

func movePath(source, target string) error {
	err := os.Rename(source, target)
	if !errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) {
		return err
	}
	if err := moveAcrossVolumes(source, target); err != nil {
		return fmt.Errorf("move across drives: %w", err)
	}
	return nil
}

func moveAcrossVolumes(source, target string) error {
	source, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return err
	}
	if filepath.Dir(source) == source {
		return fmt.Errorf("cannot move a drive root: %s", source)
	}
	if _, err := os.Lstat(target); err == nil {
		return &os.PathError{Op: "move", Path: target, Err: os.ErrExist}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	stage, err := os.MkdirTemp(filepath.Dir(target), ".dynapp-move-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	stagedItem := filepath.Join(stage, "item")

	var entries []moveEntry
	err = filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if strings.EqualFold(path, stage) {
			return fmt.Errorf("cannot move %s into itself", source)
		}
		info, err := windowsMoveInfo(path)
		if err != nil {
			return err
		}
		if info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (!entry.IsDir() && !entry.Type().IsRegular()) {
			return fmt.Errorf("cannot move this type of file across drives: %s", path)
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		stagedPath := filepath.Join(stagedItem, relative)
		if entry.IsDir() {
			err = os.Mkdir(stagedPath, 0o777)
		} else {
			err = copyWindowsFile(path, stagedPath)
		}
		if err != nil {
			return err
		}
		entries = append(entries, moveEntry{path, info})
		return nil
	})
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if err := entry.checkSource(true); err != nil {
			return err
		}
	}
	from, err := windowsMovePath(stagedItem)
	if err != nil {
		return err
	}
	to, err := windowsMovePath(target)
	if err != nil {
		return err
	}
	// MoveFile without replacement protects a destination created during the copy.
	if err := windows.MoveFile(from, to); err != nil {
		return &os.PathError{Op: "move", Path: target, Err: err}
	}

	// Delete only copied entries, so files added during the move are preserved.
	for i := len(entries) - 1; i >= 0; i-- {
		entry := entries[i]
		err := entry.checkSource(entry.info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0)
		if err == nil {
			err = os.Remove(entry.path)
		}
		if err != nil {
			return fmt.Errorf("copied to %s, but could not finish removing the source: %w", target, err)
		}
	}
	return nil
}

func (entry moveEntry) checkSource(checkContents bool) error {
	current, err := windowsMoveInfo(entry.path)
	if err != nil {
		return err
	}
	original := entry.info
	if current.VolumeSerialNumber != original.VolumeSerialNumber ||
		current.FileIndexHigh != original.FileIndexHigh || current.FileIndexLow != original.FileIndexLow ||
		current.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 ||
		(checkContents && (current.FileSizeHigh != original.FileSizeHigh ||
			current.FileSizeLow != original.FileSizeLow || current.LastWriteTime != original.LastWriteTime)) {
		return fmt.Errorf("source changed during the move: %s", entry.path)
	}
	return nil
}

func windowsMoveInfo(path string) (windows.ByHandleFileInformation, error) {
	var info windows.ByHandleFileInformation
	name, err := windowsMovePath(path)
	if err != nil {
		return info, err
	}
	handle, err := windows.CreateFile(name, windows.FILE_READ_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return info, &os.PathError{Op: "open", Path: path, Err: err}
	}
	defer windows.CloseHandle(handle)
	if err := windows.GetFileInformationByHandle(handle, &info); err != nil {
		return info, &os.PathError{Op: "stat", Path: path, Err: err}
	}
	return info, nil
}

func copyWindowsFile(source, target string) error {
	from, err := windowsMovePath(source)
	if err != nil {
		return err
	}
	to, err := windowsMovePath(target)
	if err != nil {
		return err
	}
	// CopyFileW streams the data and preserves Windows file attributes and streams.
	const failIfExists = 1
	if result, _, err := copyFileW.Call(uintptr(unsafe.Pointer(from)), uintptr(unsafe.Pointer(to)), failIfExists); result == 0 {
		return &os.LinkError{Op: "copy", Old: source, New: target, Err: err}
	}
	return nil
}

func windowsMovePath(path string) (*uint16, error) {
	// The paths are absolute. Use extended-length paths for deeply nested trees.
	if !strings.HasPrefix(path, `\\?\`) && !strings.HasPrefix(path, `\\.\`) {
		if strings.HasPrefix(path, `\\`) {
			path = `\\?\UNC\` + path[2:]
		} else {
			path = `\\?\` + path
		}
	}
	return windows.UTF16PtrFromString(path)
}
