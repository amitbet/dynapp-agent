//go:build windows

package hosted

import (
	"errors"
	"io"
	"path/filepath"
	"sync"

	"golang.org/x/sys/windows"
)

// Windows: one recursive ReadDirectoryChangesW per root, with overlapped
// I/O so Close can cancel it. An empty completion or
// ERROR_NOTIFY_ENUM_DIR means the buffer overflowed: the root is reported
// as overflow.

const watchSupported = true

const windowsNotifyMask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
	windows.FILE_NOTIFY_CHANGE_SIZE | windows.FILE_NOTIFY_CHANGE_LAST_WRITE | windows.FILE_NOTIFY_CHANGE_CREATION

// windowsNotifyBuffer is the largest buffer that also works on network
// shares.
const windowsNotifyBuffer = 64 << 10

type windowsWatcher struct {
	stop    windows.Handle
	handles []windows.Handle
	wg      sync.WaitGroup
	once    sync.Once
}

func startNativeWatcher(roots []string, sink watchSink, _ *serverLog) (io.Closer, error) {
	stop, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return nil, err
	}
	w := &windowsWatcher{stop: stop}
	for _, root := range roots {
		name, err := windows.UTF16PtrFromString(root)
		if err != nil {
			continue
		}
		handle, err := windows.CreateFile(name, windows.FILE_LIST_DIRECTORY,
			windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OVERLAPPED, 0)
		if err != nil {
			_ = w.Close()
			return nil, err
		}
		w.handles = append(w.handles, handle)
		w.wg.Add(1)
		go w.watch(root, handle, sink)
	}
	return w, nil
}

func (w *windowsWatcher) watch(root string, handle windows.Handle, sink watchSink) {
	defer w.wg.Done()
	event, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		sink.overflow(root)
		return
	}
	defer windows.CloseHandle(event)
	buf := make([]byte, windowsNotifyBuffer)
	overlapped := new(windows.Overlapped)
	for {
		*overlapped = windows.Overlapped{HEvent: event}
		if err := windows.ReadDirectoryChanges(handle, &buf[0], uint32(len(buf)), true, windowsNotifyMask, nil, overlapped, 0); err != nil {
			sink.overflow(root)
			return
		}
		which, err := windows.WaitForMultipleObjects([]windows.Handle{event, w.stop}, false, windows.INFINITE)
		if err != nil || which != windows.WAIT_OBJECT_0 {
			_ = windows.CancelIoEx(handle, overlapped)
			var done uint32
			_ = windows.GetOverlappedResult(handle, overlapped, &done, true)
			return
		}
		var n uint32
		err = windows.GetOverlappedResult(handle, overlapped, &n, false)
		if errors.Is(err, windows.ERROR_NOTIFY_ENUM_DIR) || err == nil && n == 0 {
			sink.overflow(root)
			continue
		}
		if err != nil {
			sink.overflow(root)
			return
		}
		for _, change := range parseNotifyInformation(buf[:n]) {
			if op := windowsOp(change.action); op != "" && change.name != "" {
				sink.add(filepath.Join(root, change.name), op)
			}
		}
	}
}

func (w *windowsWatcher) Close() error {
	w.once.Do(func() {
		_ = windows.SetEvent(w.stop)
		w.wg.Wait()
		for _, handle := range w.handles {
			_ = windows.CloseHandle(handle)
		}
		_ = windows.CloseHandle(w.stop)
	})
	return nil
}
