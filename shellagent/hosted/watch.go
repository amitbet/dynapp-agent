package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// File watching (server.files "watch": true, capability fs.watch).
//
// The agent watches every existing root recursively with the platform's
// native mechanism (watch_darwin.go: FSEvents; watch_linux.go: inotify;
// watch_windows.go: ReadDirectoryChangesW) and coalesces bursts into
// batches {changes: [{path, op}], overflow?: [root]}. Paths are host paths
// spelled under the configured root, like fs.*. A batch is ready once the
// roots were quiet for watchQuiet, or watchMaxDelay after its first change.
//
// Exactly one consumer path is active per server (Spec.watchByHook):
//
//   - call mode (today's runtime): a loop calls the guest hook onFsChange
//     with each batch (in ctx.changes / ctx.overflow), serialized with
//     every other call. The fs.watch op answers Unavailable.
//   - service mode: the guest long-polls the fs.watch op; no hook runs.
//
// Memory is bounded: at most maxWatchChanges distinct paths wait for the
// consumer. Past that, a root's pending changes are dropped and the root
// is listed in overflow, meaning "rescan it".

const (
	watchQuiet      = 250 * time.Millisecond
	watchMaxDelay   = time.Second
	maxWatchChanges = 4096
	// maxWatchWait caps one fs.watch long-poll's timeoutMs.
	maxWatchWait = 10 * time.Minute
)

// Change ops.
const (
	watchCreate = "create"
	watchWrite  = "write"
	watchRemove = "remove"
	watchRename = "rename"
)

// FSChange is one changed path.
type FSChange struct {
	Path string `json:"path"`
	Op   string `json:"op"`
}

// WatchBatch is what fs.watch returns and onFsChange receives.
type WatchBatch struct {
	Changes  []FSChange `json:"changes"`
	Overflow []string   `json:"overflow,omitempty"`
}

// watchSink receives native events. Paths are real (symlink-resolved)
// paths under one of the watched real roots.
type watchSink interface {
	add(realPath, op string)
	// overflow reports lost events under the root that contains realPath.
	overflow(realPath string)
}

var errWatchClosed = &hostError{Code: "Unavailable", Message: "file watching stopped"}

// FilesWatch reports whether server.files asks for change notifications.
func (s *Spec) FilesWatch() bool {
	p := s.permission(PermFiles)
	return p != nil && p.Watch
}

// watchByHook chooses the consumer path: true delivers batches through the
// onFsChange hook (call mode), false leaves them to the fs.watch long-poll
// (service mode, where every host op runs on its own goroutine).
func (s *Spec) watchByHook() bool {
	return !s.Service
}

type pendingChange struct {
	FSChange
	root string // fileRoot.Path
}

// watchHub coalesces native events for one server.
type watchHub struct {
	roots    []fileRoot
	quiet    time.Duration
	maxDelay time.Duration
	limit    int
	byHook   bool

	mu          sync.Mutex
	changes     []pendingChange
	index       map[string]int
	overflowed  []string
	first, last time.Time
	ready       bool

	kick    chan struct{}
	readyCh chan struct{}
	done    chan struct{}
	once    sync.Once
}

func newWatchHub(roots []fileRoot, byHook bool) *watchHub {
	return &watchHub{roots: roots, quiet: watchQuiet, maxDelay: watchMaxDelay, limit: maxWatchChanges, byHook: byHook,
		index: map[string]int{}, kick: make(chan struct{}, 1), readyCh: make(chan struct{}, 1), done: make(chan struct{})}
}

func signal(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (w *watchHub) close() { w.once.Do(func() { close(w.done) }) }

// rootFor finds the root whose real path contains real (the deepest one)
// and returns the host spelling of real under it. macOS and Windows file
// systems usually ignore case, and their watchers report the on-disk case.
func (w *watchHub) rootFor(real string) (fileRoot, string, bool) {
	best, rel := -1, ""
	for i, root := range w.roots {
		r, ok := relUnder(root.real, real)
		if ok && (best < 0 || len(root.real) > len(w.roots[best].real)) {
			best, rel = i, r
		}
	}
	if best < 0 {
		return fileRoot{}, "", false
	}
	root := w.roots[best]
	if rel == "." {
		return root, root.Path, true
	}
	return root, filepath.Join(root.Path, rel), true
}

func relUnder(root, target string) (string, bool) {
	if within(root, target) {
		rel, err := filepath.Rel(root, target)
		return rel, err == nil
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "windows" {
		return "", false
	}
	sep := string(filepath.Separator)
	prefix := strings.TrimSuffix(root, sep) + sep
	switch {
	case strings.EqualFold(root, target):
		return ".", true
	case len(target) > len(prefix) && strings.EqualFold(target[:len(prefix)], prefix):
		return target[len(prefix):], true
	}
	return "", false
}

func (w *watchHub) add(real, op string) {
	root, hostPath, ok := w.rootFor(real)
	if !ok {
		return
	}
	now := time.Now()
	w.mu.Lock()
	defer w.mu.Unlock()
	if slices.Contains(w.overflowed, root.Path) {
		// The consumer rescans the root anyway.
		w.touchLocked(now)
		return
	}
	if i, seen := w.index[hostPath]; seen {
		w.changes[i].Op = mergeWatchOp(w.changes[i].Op, op)
	} else if len(w.changes) >= w.limit {
		w.overflowLocked(root)
	} else {
		w.index[hostPath] = len(w.changes)
		w.changes = append(w.changes, pendingChange{FSChange{Path: hostPath, Op: op}, root.Path})
	}
	w.touchLocked(now)
}

func (w *watchHub) overflow(real string) {
	root, _, ok := w.rootFor(real)
	if !ok {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.overflowLocked(root)
	w.touchLocked(time.Now())
}

// overflowAll marks every root (for example after a failed hook call).
func (w *watchHub) overflowAll() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, root := range w.roots {
		w.overflowLocked(root)
	}
	w.touchLocked(time.Now())
}

// overflowLocked drops the root's pending changes and lists the root.
func (w *watchHub) overflowLocked(root fileRoot) {
	if slices.Contains(w.overflowed, root.Path) {
		return
	}
	w.overflowed = append(w.overflowed, root.Path)
	kept := w.changes[:0]
	clear(w.index)
	for _, change := range w.changes {
		if change.root == root.Path {
			continue
		}
		w.index[change.Path] = len(kept)
		kept = append(kept, change)
	}
	clear(w.changes[len(kept):])
	w.changes = kept
}

func (w *watchHub) touchLocked(now time.Time) {
	if w.first.IsZero() {
		w.first = now
	}
	w.last = now
	signal(w.kick)
}

// mergeWatchOp folds a path's later op into its pending one: a file
// created and then written is still new; otherwise the latest op wins.
func mergeWatchOp(previous, next string) string {
	if previous == watchCreate && next == watchWrite {
		return watchCreate
	}
	return next
}

// run marks a batch ready once the roots were quiet for w.quiet, or
// w.maxDelay after its first change.
func (w *watchHub) run() {
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-w.kick:
		case <-timer.C:
		}
		w.mu.Lock()
		if w.first.IsZero() {
			w.mu.Unlock()
			continue
		}
		deadline := w.last.Add(w.quiet)
		if limit := w.first.Add(w.maxDelay); limit.Before(deadline) {
			deadline = limit
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			w.ready = true
			w.mu.Unlock()
			signal(w.readyCh)
			continue
		}
		w.mu.Unlock()
		timer.Reset(wait)
	}
}

// take returns the ready batch, or nil.
func (w *watchHub) take() *WatchBatch {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.ready {
		return nil
	}
	batch := &WatchBatch{Changes: make([]FSChange, len(w.changes)), Overflow: w.overflowed}
	for i, change := range w.changes {
		batch.Changes[i] = change.FSChange
	}
	w.changes, w.overflowed, w.index = nil, nil, map[string]int{}
	w.first, w.last, w.ready = time.Time{}, time.Time{}, false
	return batch
}

// next blocks until a batch is ready, ctx ends or the hub closes.
func (w *watchHub) next(ctx context.Context) (*WatchBatch, error) {
	for {
		if batch := w.take(); batch != nil {
			// Another waiter may be blocked on the same signal.
			if w.hasReady() {
				signal(w.readyCh)
			}
			return batch, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-w.done:
			return nil, errWatchClosed
		case <-w.readyCh:
		}
	}
}

func (w *watchHub) hasReady() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ready
}

// watchNext blocks until a batch of changes is ready or ctx ends. It is
// the fs.watch long-poll's body.
func (h *hostAPI) watchNext(ctx context.Context) (any, error) {
	if !h.spec.Has(PermFiles) {
		return nil, denied(PermFiles)
	}
	if !h.spec.FilesWatch() {
		return nil, &hostError{Code: "PermissionDenied", Message: `server.files does not declare "watch": true`}
	}
	hub := h.watcher()
	if hub == nil {
		return nil, &hostError{Code: "Unavailable", Message: "file watching is not running on this agent"}
	}
	if hub.byHook {
		return nil, &hostError{Code: "Unavailable", Message: "this server receives file changes through the onFsChange hook"}
	}
	batch, err := hub.next(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return WatchBatch{Changes: []FSChange{}}, nil
		}
		if ctx.Err() != nil {
			return nil, &hostError{Code: "Cancelled", Message: "the watch was cancelled"}
		}
		return nil, err
	}
	return batch, nil
}

// fsWatchOp is the fs.watch host op: {timeoutMs?}. Without timeoutMs it
// waits until changes arrive; with it, an empty batch reports a timeout.
func (h *hostAPI) fsWatchOp(ctx context.Context, payload json.RawMessage) (any, error) {
	var args struct {
		TimeoutMs json.Number `json:"timeoutMs"`
	}
	if len(payload) > 0 && string(payload) != "null" {
		if err := decodeArgs(payload, &args); err != nil {
			return nil, err
		}
	}
	if args.TimeoutMs != "" {
		ms, err := args.TimeoutMs.Int64()
		if err != nil || ms < 1 || time.Duration(ms)*time.Millisecond > maxWatchWait {
			return nil, invalid("timeoutMs must be 1 to %d", maxWatchWait.Milliseconds())
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(ms)*time.Millisecond)
		defer cancel()
	}
	return h.watchNext(ctx)
}

// watchState lives on hostAPI (one per running server).
type watchState struct {
	mu  sync.Mutex
	hub *watchHub
}

func (h *hostAPI) watcher() *watchHub {
	if h.parent != nil {
		return h.parent.watcher()
	}
	h.watching.mu.Lock()
	defer h.watching.mu.Unlock()
	return h.watching.hub
}

// startWatching starts the native watcher and, in call mode, the
// onFsChange loop. Both stop when the server stops (h.work.ctx ends); a
// folder-list change restarts the server, so watchers follow it.
func (h *hostAPI) startWatching(s *server) {
	if !h.spec.FilesWatch() {
		return
	}
	if !watchSupported {
		s.log.Add("warn", "file watching is not available on "+runtime.GOOS)
		return
	}
	roots := h.fileRoots()
	hub := newWatchHub(roots, h.spec.watchByHook())
	reals := make([]string, 0, len(roots))
	for _, root := range roots {
		reals = append(reals, root.real)
	}
	native, err := startNativeWatcher(reals, hub, s.log)
	if err != nil {
		s.log.Add("warn", "file watching unavailable: "+err.Error())
		return
	}
	h.watching.mu.Lock()
	h.watching.hub = hub
	h.watching.mu.Unlock()
	h.work.wg.Add(1)
	go func() {
		defer h.work.wg.Done()
		go hub.run()
		<-h.work.ctx.Done()
		_ = native.Close()
		hub.close()
	}()
	if hub.byHook {
		h.work.wg.Add(1)
		go h.fsChangeHooks(s, hub)
	}
}

// fsChangeHooks delivers batches to the onFsChange hook until the server
// stops. A failed call loses its batch, so its roots are reported as
// overflow in the next one (the guest rescans them).
func (h *hostAPI) fsChangeHooks(s *server, hub *watchHub) {
	defer h.work.wg.Done()
	var lastWarn time.Time
	for {
		batch, err := hub.next(h.work.ctx)
		if err != nil {
			return
		}
		ctx := map[string]any{"storeId": s.storeID, "now": time.Now().UnixMilli(), "changes": batch.Changes}
		if len(batch.Overflow) > 0 {
			ctx["overflow"] = batch.Overflow
		}
		if _, err := s.call("hook", map[string]any{"name": "onFsChange", "ctx": ctx}); err != nil {
			if errors.Is(err, errSandboxStopped) {
				continue
			}
			if time.Since(lastWarn) > tickWarnInterval {
				s.log.Addf("warn", "onFsChange failed; its folders will be reported as overflow: %v", err)
				lastWarn = time.Now()
			}
			hub.overflowAll()
		}
	}
}
