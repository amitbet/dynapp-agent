//go:build darwin

package hosted

import (
	"errors"
	"io"
	"os"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// macOS: FSEvents through purego, so the watcher works in CGO_ENABLED=0
// builds too. One stream per server watches every root (file-level events,
// no defer); its callback runs on a private serial dispatch queue.

const watchSupported = true

const (
	fseCreateFlagNoDefer    = 0x00000002
	fseCreateFlagWatchRoot  = 0x00000004
	fseCreateFlagFileEvents = 0x00000010
	fseEventIDSinceNow      = ^uint64(0)
	cfStringEncodingUTF8    = 0x08000100
	// fseLatency is FSEvents' own coalescing, in seconds; the hub adds its
	// quiet period on top.
	fseLatency = 0.05
)

type fseventsContext struct {
	version         int
	info            uintptr
	retain, release uintptr
	copyDescription uintptr
}

var fsevents struct {
	once sync.Once
	err  error

	streamCreate     func(allocator, callback uintptr, context *fseventsContext, paths uintptr, since uint64, latency float64, flags uint32) uintptr
	streamSetQueue   func(stream, queue uintptr)
	streamStart      func(stream uintptr) bool
	streamStop       func(stream uintptr)
	streamInvalidate func(stream uintptr)
	streamRelease    func(stream uintptr)
	stringCreate     func(allocator uintptr, text string, encoding uint32) uintptr
	arrayCreate      func(allocator uintptr, values *uintptr, count int, callbacks uintptr) uintptr
	release          func(object uintptr)
	queueCreate      func(label string, attr uintptr) uintptr
	queueRelease     func(object uintptr)
	arrayCallbacks   uintptr
	callback         uintptr
	mu               sync.Mutex
	streams          map[uintptr]*fseventsWatcher
	nextID           uintptr
}

func loadFSEvents() error {
	fsevents.once.Do(func() {
		services, err := purego.Dlopen("/System/Library/Frameworks/CoreServices.framework/CoreServices", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			fsevents.err = err
			return
		}
		foundation, err := purego.Dlopen("/System/Library/Frameworks/CoreFoundation.framework/CoreFoundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			fsevents.err = err
			return
		}
		system, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			fsevents.err = err
			return
		}
		if fsevents.arrayCallbacks, err = purego.Dlsym(foundation, "kCFTypeArrayCallBacks"); err != nil {
			fsevents.err = err
			return
		}
		purego.RegisterLibFunc(&fsevents.streamCreate, services, "FSEventStreamCreate")
		purego.RegisterLibFunc(&fsevents.streamSetQueue, services, "FSEventStreamSetDispatchQueue")
		purego.RegisterLibFunc(&fsevents.streamStart, services, "FSEventStreamStart")
		purego.RegisterLibFunc(&fsevents.streamStop, services, "FSEventStreamStop")
		purego.RegisterLibFunc(&fsevents.streamInvalidate, services, "FSEventStreamInvalidate")
		purego.RegisterLibFunc(&fsevents.streamRelease, services, "FSEventStreamRelease")
		purego.RegisterLibFunc(&fsevents.stringCreate, foundation, "CFStringCreateWithCString")
		purego.RegisterLibFunc(&fsevents.arrayCreate, foundation, "CFArrayCreate")
		purego.RegisterLibFunc(&fsevents.release, foundation, "CFRelease")
		purego.RegisterLibFunc(&fsevents.queueCreate, system, "dispatch_queue_create")
		purego.RegisterLibFunc(&fsevents.queueRelease, system, "dispatch_release")
		// One callback for every stream (purego callbacks are never freed);
		// the context's info field names the stream.
		fsevents.callback = purego.NewCallback(fseventsCallback)
		fsevents.streams = map[uintptr]*fseventsWatcher{}
	})
	return fsevents.err
}

// fseventsCallback is FSEventStreamCallback. paths is a char** array.
func fseventsCallback(_ uintptr, info uintptr, count uintptr, paths, flags, _ unsafe.Pointer) {
	fsevents.mu.Lock()
	watcher := fsevents.streams[info]
	fsevents.mu.Unlock()
	if watcher == nil || count == 0 {
		return
	}
	pathList := unsafe.Slice((**byte)(paths), count)
	flagList := unsafe.Slice((*uint32)(flags), count)
	for i := range pathList {
		watcher.event(cString(pathList[i]), flagList[i])
	}
}

func cString(p *byte) string {
	if p == nil {
		return ""
	}
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

type fseventsWatcher struct {
	id     uintptr
	sink   watchSink
	stream uintptr
	queue  uintptr
	once   sync.Once
}

func (w *fseventsWatcher) event(path string, flags uint32) {
	if fseventsOverflow(flags) {
		w.sink.overflow(path)
		return
	}
	_, err := os.Lstat(path)
	if op := fseventsOp(flags, err == nil); op != "" {
		w.sink.add(path, op)
	}
}

func startNativeWatcher(roots []string, sink watchSink, _ *serverLog) (io.Closer, error) {
	if len(roots) == 0 {
		return io.NopCloser(nil), nil
	}
	if err := loadFSEvents(); err != nil {
		return nil, err
	}
	values := make([]uintptr, 0, len(roots))
	defer func() {
		for _, value := range values {
			fsevents.release(value)
		}
	}()
	for _, root := range roots {
		value := fsevents.stringCreate(0, root, cfStringEncodingUTF8)
		if value == 0 {
			return nil, errors.New("FSEvents: could not create a path string")
		}
		values = append(values, value)
	}
	array := fsevents.arrayCreate(0, &values[0], len(values), fsevents.arrayCallbacks)
	if array == 0 {
		return nil, errors.New("FSEvents: could not create the path list")
	}
	defer fsevents.release(array)

	fsevents.mu.Lock()
	fsevents.nextID++
	watcher := &fseventsWatcher{id: fsevents.nextID, sink: sink}
	fsevents.streams[watcher.id] = watcher
	fsevents.mu.Unlock()
	context := &fseventsContext{info: watcher.id}
	watcher.stream = fsevents.streamCreate(0, fsevents.callback, context, array, fseEventIDSinceNow, fseLatency,
		fseCreateFlagNoDefer|fseCreateFlagWatchRoot|fseCreateFlagFileEvents)
	if watcher.stream == 0 {
		watcher.forget()
		return nil, errors.New("FSEvents: could not create the stream")
	}
	watcher.queue = fsevents.queueCreate("io.dynapp.hosted.fswatch", 0)
	fsevents.streamSetQueue(watcher.stream, watcher.queue)
	if !fsevents.streamStart(watcher.stream) {
		fsevents.streamInvalidate(watcher.stream)
		fsevents.streamRelease(watcher.stream)
		fsevents.queueRelease(watcher.queue)
		watcher.forget()
		return nil, errors.New("FSEvents: could not start the stream")
	}
	return watcher, nil
}

func (w *fseventsWatcher) forget() {
	fsevents.mu.Lock()
	delete(fsevents.streams, w.id)
	fsevents.mu.Unlock()
}

func (w *fseventsWatcher) Close() error {
	w.once.Do(func() {
		// Late callbacks find no watcher and drop their events.
		w.forget()
		fsevents.streamStop(w.stream)
		fsevents.streamInvalidate(w.stream)
		fsevents.streamRelease(w.stream)
		fsevents.queueRelease(w.queue)
	})
	return nil
}
