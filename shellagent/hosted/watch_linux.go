//go:build linux

package hosted

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// Linux: one inotify instance per server with a watch per folder. New
// folders get watches (and their existing entries are reported as
// created); IN_Q_OVERFLOW and a full watch table report overflow.

const watchSupported = true

type inotifyWatcher struct {
	file  *os.File
	fd    int
	sink  watchSink
	roots []string
	log   *serverLog

	mu    sync.Mutex
	wds   map[int32]string
	paths map[string]int32
	// full is set once the kernel refused a watch (fs.inotify.max_user_watches).
	full bool
}

func startNativeWatcher(roots []string, sink watchSink, log *serverLog) (io.Closer, error) {
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		return nil, err
	}
	// A non-blocking descriptor makes the File pollable: Read parks the
	// goroutine and Close wakes it.
	w := &inotifyWatcher{file: os.NewFile(uintptr(fd), "inotify"), fd: fd, sink: sink, roots: roots, log: log,
		wds: map[int32]string{}, paths: map[string]int32{}}
	for _, root := range roots {
		w.addTree(root, false)
	}
	go w.read()
	return w, nil
}

func (w *inotifyWatcher) Close() error { return w.file.Close() }

// addTree watches dir and every folder below it. With report, entries
// found below dir are reported as created: they may have appeared before
// the watch existed.
func (w *inotifyWatcher) addTree(dir string, report bool) {
	_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if report && path != dir {
			w.sink.add(path, watchCreate)
		}
		if !entry.IsDir() {
			return nil
		}
		wd, err := unix.InotifyAddWatch(w.fd, path, inotifyWatchMask)
		if err != nil {
			if errors.Is(err, unix.ENOSPC) {
				w.mu.Lock()
				first := !w.full
				w.full = true
				w.mu.Unlock()
				if first && w.log != nil {
					w.log.Add("warn", "the inotify watch limit is reached; raise fs.inotify.max_user_watches")
				}
				w.sink.overflow(path)
				return filepath.SkipAll
			}
			return nil
		}
		w.mu.Lock()
		w.wds[int32(wd)] = path
		w.paths[path] = int32(wd)
		w.mu.Unlock()
		return nil
	})
}

// forget drops the watches of dir and every folder below it (after the
// folder moved away).
func (w *inotifyWatcher) forget(dir string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	prefix := dir + string(filepath.Separator)
	for path, wd := range w.paths {
		if path == dir || strings.HasPrefix(path, prefix) {
			_, _ = unix.InotifyRmWatch(w.fd, uint32(wd))
			delete(w.paths, path)
			delete(w.wds, wd)
		}
	}
}

func (w *inotifyWatcher) read() {
	buf := make([]byte, 64<<10)
	for {
		n, err := w.file.Read(buf)
		if err != nil {
			return
		}
		for _, event := range parseInotify(buf[:n]) {
			w.handle(event)
		}
	}
}

func (w *inotifyWatcher) handle(event inotifyEvent) {
	if event.mask&inQOverflow != 0 {
		for _, root := range w.roots {
			w.sink.overflow(root)
		}
		return
	}
	w.mu.Lock()
	dir, known := w.wds[event.wd]
	if event.mask&inIgnored != 0 && known {
		delete(w.wds, event.wd)
		if w.paths[dir] == event.wd {
			delete(w.paths, dir)
		}
	}
	w.mu.Unlock()
	if !known {
		return
	}
	if event.mask&(inDeleteSelf|inMoveSelf) != 0 {
		// Reported by the parent folder's watch, except for a root.
		for _, root := range w.roots {
			if root == dir {
				w.sink.overflow(root)
			}
		}
		return
	}
	if event.name == "" {
		return
	}
	path := filepath.Join(dir, event.name)
	if op := inotifyOp(event.mask); op != "" {
		w.sink.add(path, op)
	}
	if event.mask&inIsDir != 0 {
		switch {
		case event.mask&(inCreate|inMovedTo) != 0:
			w.addTree(path, true)
		case event.mask&inMovedFrom != 0:
			w.forget(path)
		}
	}
}
