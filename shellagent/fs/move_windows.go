package fs

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	copyFileExW          = windows.NewLazySystemDLL("kernel32.dll").NewProc("CopyFileExW")
	copyProgressCallback = windows.NewCallback(func(_, transferred, _, _, _, _, _, _, id uintptr) uintptr {
		if handler, ok := copyProgressHandlers.Load(id); ok {
			handler.(func(int64))(int64(transferred))
		}
		return 0 // PROGRESS_CONTINUE
	})
	copyProgressHandlers sync.Map
	copyProgressID       atomic.Uintptr
)

type moveEntry struct {
	path string
	info windows.ByHandleFileInformation
}

func movePath(source, target string, report func(MoveProgress)) error {
	err := os.Rename(source, target)
	if !errors.Is(err, windows.ERROR_NOT_SAME_DEVICE) {
		return err
	}
	if err := moveAcrossVolumes(source, target, report); err != nil {
		return fmt.Errorf("move across drives: %w", err)
	}
	return nil
}

func moveAcrossVolumes(source, target string, report func(MoveProgress)) error {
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
	var totalBytes int64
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
		if !entry.IsDir() {
			totalBytes += moveFileSize(info)
		}
		entries = append(entries, moveEntry{path, info})
		return nil
	})
	if err != nil {
		return err
	}

	var copied int64
	var lastReport time.Time
	for _, entry := range entries {
		relative, err := filepath.Rel(source, entry.path)
		if err != nil {
			return err
		}
		stagedPath := filepath.Join(stagedItem, relative)
		if entry.info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
			if err := os.Mkdir(stagedPath, 0o777); err != nil {
				return err
			}
			continue
		}
		size := moveFileSize(entry.info)
		var reportFile func(int64)
		if report != nil {
			reportFile = func(transferred int64) {
				if time.Since(lastReport) >= 150*time.Millisecond {
					lastReport = time.Now()
					report(MoveProgress{Phase: "copy", Name: filepath.Base(entry.path), Bytes: copied + min(transferred, size), TotalBytes: totalBytes})
				}
			}
			reportFile(0)
		}
		if err := copyWindowsFile(entry.path, stagedPath, reportFile); err != nil {
			return err
		}
		copied += size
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
	if report != nil {
		report(MoveProgress{Phase: "remove", Bytes: copied, TotalBytes: totalBytes})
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

func moveFileSize(info windows.ByHandleFileInformation) int64 {
	return int64(info.FileSizeHigh)<<32 | int64(info.FileSizeLow)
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

func copyWindowsFile(source, target string, report func(int64)) error {
	from, err := windowsMovePath(source)
	if err != nil {
		return err
	}
	to, err := windowsMovePath(target)
	if err != nil {
		return err
	}
	var callback, id uintptr
	// On 32-bit Windows the native callback passes 64-bit counts in pairs of
	// words. Those builds can still report at file boundaries.
	if report != nil && unsafe.Sizeof(id) == 8 {
		id = copyProgressID.Add(1)
		copyProgressHandlers.Store(id, report)
		defer copyProgressHandlers.Delete(id)
		callback = copyProgressCallback
	}
	const failIfExists = 1
	if result, _, err := copyFileExW.Call(uintptr(unsafe.Pointer(from)), uintptr(unsafe.Pointer(to)), callback, id, 0, failIfExists); result == 0 {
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
