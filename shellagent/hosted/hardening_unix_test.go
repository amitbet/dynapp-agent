//go:build !windows

package hosted

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/proc"
)

// Finding 3: a component swapped for an escaping symlink after the check
// cannot be opened.
func TestConfinedOpenResistsSwap(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "media")
	outside := filepath.Join(base, "outside")
	_ = os.MkdirAll(filepath.Join(root, "show"), 0o700)
	_ = os.MkdirAll(outside, 0o700)
	_ = os.WriteFile(filepath.Join(root, "show", "a.txt"), []byte("inside"), 0o600)
	_ = os.WriteFile(filepath.Join(outside, "a.txt"), []byte("secret"), 0o600)
	h := filesHost(t, root)
	path, err := h.resolveFile(filepath.Join(root, "show", "a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Rename(filepath.Join(root, "show"), filepath.Join(root, "show.bak"))
	if err := os.Symlink(outside, filepath.Join(root, "show")); err != nil {
		t.Fatal(err)
	}
	if file, err := path.open(); err == nil {
		file.Close()
		t.Fatal("the swapped symlink was followed out of the root")
	}
}

// Finding 8: FIFOs and other special files are refused without blocking.
func TestSpecialFilesAreRefused(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "pipe.mkv")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skip(err)
	}
	h := filesHost(t, root)
	h.spec.Permissions = append(h.spec.Permissions, Permission{Permission: PermMedia, Reason: "Runs media tools for this test server."})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for _, op := range []string{"fs.read", "media.probe"} {
			if _, herr := hostCall(t, h, op, map[string]any{"path": fifo}); herr == nil || herr.Code != "InvalidArgument" {
				t.Errorf("%s on a FIFO: %v", op, herr)
			}
		}
		if _, herr := hostCall(t, h, "image.info", map[string]any{"source": map[string]any{"path": fifo}}); herr == nil {
			t.Error("image.info read a FIFO")
		}
		if entry, herr := hostCall(t, h, "fs.stat", map[string]any{"path": fifo}); herr != nil || entry["isDir"] != false {
			t.Errorf("fs.stat on a FIFO: %v %v", entry, herr)
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a FIFO blocked the host")
	}
}

// Finding 15: pruning advances a cursor and deletes outside the lock;
// finding 14: a request for a pruned segment restarts the job instead of
// waiting for a file that will never come back.
func TestTickPrunesAndEvictedSegmentRestarts(t *testing.T) {
	m := newMediaJobs(t.TempDir(), newServerLog(filepath.Join(t.TempDir(), "log")))
	defer m.close()
	spec := &transcodeSpec{JobID: "j", Path: "/x", Output: "hls", VideoCodec: "h264", SegmentSeconds: 10}
	m.mu.Lock()
	job, _, err := m.newJobLocked(spec, "hls", "k")
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "30")
	proc.ConfigureChild(cmd)
	if err := job.startProcess(cmd); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < 40; n++ {
		_ = os.WriteFile(job.segmentPath(n), []byte("x"), 0o600)
	}
	m.mu.Lock()
	job.lastSegment = 39
	m.mu.Unlock()
	m.tick()
	if _, err := os.Stat(job.segmentPath(8)); !os.IsNotExist(err) {
		t.Fatal("segment 8 (more than 300 s behind) was kept")
	}
	if _, err := os.Stat(job.segmentPath(9)); err != nil {
		t.Fatal("segment 9 was pruned too early")
	}
	m.mu.Lock()
	earliest := job.earliest
	m.mu.Unlock()
	if earliest != 9 {
		t.Fatalf("earliest = %d", earliest)
	}
	// Seeking back to a pruned segment restarts at it; the fake source fails
	// the restart, which proves no 30 s wait happened.
	spec.SegmentIndex = 3
	started := time.Now()
	_, err = m.segment(context.Background(), "ffmpeg", "k", spec, func(context.Context, *mediaJob) error {
		if !job.exited() {
			t.Error("previous encoder still running at replacement startup")
		}
		return &hostError{Code: "Unavailable", Message: "restarted"}
	})
	if err == nil || !strings.Contains(err.Error(), "restarted") || time.Since(started) > 5*time.Second {
		t.Fatalf("seek to an evicted segment: %v after %v", err, time.Since(started))
	}
	if !job.exited() {
		t.Fatal("the old encoder kept running")
	}
}

func TestAbandonedSegmentReapsEncoder(t *testing.T) {
	m := newMediaJobs(t.TempDir(), newServerLog(filepath.Join(t.TempDir(), "log")))
	defer m.close()
	spec := &transcodeSpec{JobID: "client", Output: "hls", SegmentSeconds: 6}
	m.mu.Lock()
	job, _, err := m.newJobLocked(spec, "hls", "k")
	if err == nil {
		cmd := exec.Command("sleep", "30")
		proc.ConfigureChild(cmd)
		err = job.startProcess(cmd)
	}
	m.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = m.segment(ctx, "ffmpeg", "k", spec, nil)
	if err != context.Canceled || !job.exited() {
		t.Fatalf("abandoned segment: %v, exited %v", err, job.exited())
	}
}
