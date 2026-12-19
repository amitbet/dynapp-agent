package hosted

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/hosted/internal/mkvremux"
)

const (
	maxIndexBytes = 12 << 20
	maxIndexStore = 2 << 30
)

type indexRequest struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
}
type indexStore struct {
	dir    string
	log    *serverLog
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	work   chan indexRequest
	mu     sync.Mutex
	seen   map[string]indexRequest
	// Accessed by the single writer only.
	written int64
}

func newIndexStore(h *hostAPI) *indexStore {
	ctx, cancel := context.WithCancel(context.Background())
	d := &indexStore{dir: filepath.Join(h.dataDir, "keyframe-index"), log: h.log, ctx: ctx, cancel: cancel, done: make(chan struct{}), work: make(chan indexRequest, 8192), seen: map[string]indexRequest{}}
	go d.loop(h)
	return d
}
func (d *indexStore) close() {
	if d != nil {
		d.cancel()
		<-d.done
	}
}

func (h *hostAPI) indexKeyframes(payload json.RawMessage) (any, error) {
	if !h.spec.Has(PermMedia) || !h.spec.MediaTranscode() || h.media == nil || h.media.remux.disk == nil {
		return nil, denied(PermMedia)
	}
	if !h.spec.Has(PermFiles) {
		return nil, denied(PermFiles)
	}
	var args struct {
		Files []indexRequest `json:"files"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	if len(args.Files) > 128 {
		return nil, invalid("at most 128 files per index batch")
	}
	return h.media.remux.disk.enqueue(args.Files), nil
}

// Hints can only suppress duplicate background work. They are never used
// to authorize files or to decide whether a persisted index is valid.
func (d *indexStore) enqueue(files []indexRequest) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, r := range files {
		if len(r.Path) > 4096 || !filepath.IsAbs(r.Path) {
			continue
		}
		if old, ok := d.seen[r.Path]; ok && old == r && r.Modified != 0 {
			continue
		}
		select {
		case d.work <- r:
			if len(d.seen) >= 65536 {
				clear(d.seen)
			}
			d.seen[r.Path] = r
			n++
		default:
			return n
		}
	}
	return n
}

func (d *indexStore) loop(h *hostAPI) {
	defer close(d.done)
	for {
		select {
		case <-d.ctx.Done():
			return
		case r := <-d.work:
			if d.ctx.Err() != nil {
				return
			}
			start := time.Now()
			result, err := d.process(h, r.Path)
			if err != nil {
				d.mu.Lock()
				if d.seen[r.Path] == r {
					delete(d.seen, r.Path)
				}
				d.mu.Unlock()
				if d.ctx.Err() == nil {
					d.log.Addf("warn", "keyframe index %s: %s (%v)", indexName(r.Path)[:12], result, time.Since(start))
				}
			} else if result != "unchanged" {
				h.media.remux.mu.Lock()
				for i, e := range h.media.remux.entries {
					if e.failure != nil && e.path == r.Path {
						h.media.remux.entries[i] = remuxEntry{}
					}
				}
				h.media.remux.mu.Unlock()
				d.log.Addf("info", "keyframe index %s: %s (%v)", indexName(r.Path)[:12], result, time.Since(start))
			}
		}
	}
}

func indexName(path string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(filepath.Clean(path))))
}
func (d *indexStore) process(h *hostAPI, path string) (status string, err error) {
	defer func() {
		if recover() != nil {
			status, err = "invalid sample table", errRemux
		}
	}()
	in, e := h.openMediaInput(path, false)
	if e != nil {
		return "cannot open authorized input", e
	}
	defer in.close()
	ctx, cancel := context.WithTimeout(d.ctx, 3*time.Minute)
	defer cancel()
	return d.build(ctx, path, in.files[0])
}

type savedIndex struct {
	stamp        [32]byte
	video, audio int
	times        []float64
	packets      []byte
}

func indexStamp(path string, f *os.File, info os.FileInfo) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("kf1:%s:%d:%d:%s", indexName(path), info.Size(), info.ModTime().UnixNano(), keyframeID(f, info))))
}
func (d *indexStore) name(path string) string { return filepath.Join(d.dir, indexName(path)+".idx") }
func (d *indexStore) read(path string, stamp [32]byte, onlyHeader bool) (*savedIndex, error) {
	f, err := os.Open(d.name(path))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var header [80]byte
	if _, err = io.ReadFull(f, header[:]); err != nil {
		return nil, err
	}
	if !bytes.Equal(header[:32], stamp[:]) {
		return nil, os.ErrNotExist
	}
	num := binary.LittleEndian.Uint32
	n, size := num(header[40:]), num(header[44:])
	info, err := f.Stat()
	if err != nil || n > 20001 || size > maxIndexBytes || size < n*8 || int64(size)+80 != info.Size() {
		return nil, errRemux
	}
	if onlyHeader {
		return nil, nil
	}
	buf := make([]byte, size)
	if _, err = io.ReadFull(f, buf); err != nil {
		return nil, err
	}
	hash := sha256.New()
	hash.Write(header[:48])
	hash.Write(buf)
	if !bytes.Equal(hash.Sum(nil), header[48:]) {
		return nil, errRemux
	}
	result := &savedIndex{stamp: stamp, video: int(num(header[32:])), audio: int(num(header[36:])), times: make([]float64, n), packets: buf[n*8:]}
	for i := range result.times {
		result.times[i] = math.Float64frombits(binary.LittleEndian.Uint64(buf[i*8:]))
	}
	return result, nil
}
func (d *indexStore) save(path string, s *savedIndex) error {
	var header [80]byte
	copy(header[:], s.stamp[:])
	put := binary.LittleEndian.PutUint32
	put(header[32:], uint32(s.video))
	put(header[36:], uint32(s.audio))
	put(header[40:], uint32(len(s.times)))
	buf := make([]byte, 8*len(s.times))
	for i, v := range s.times {
		binary.LittleEndian.PutUint64(buf[i*8:], math.Float64bits(v))
	}
	size := len(buf) + len(s.packets)
	if size > maxIndexBytes || len(s.times) > 20001 {
		return errRemux
	}
	put(header[44:], uint32(size))
	hash := sha256.New()
	hash.Write(header[:48])
	hash.Write(buf)
	hash.Write(s.packets)
	copy(header[48:], hash.Sum(nil))
	if err := os.MkdirAll(d.dir, 0700); err != nil {
		return err
	}
	if d.written == 0 || d.written >= 32<<20 {
		d.prune()
		d.written = 0
	}
	tmp, err := os.CreateTemp(d.dir, ".building-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	for _, p := range [][]byte{header[:], buf, s.packets} {
		if _, err = tmp.Write(p); err != nil {
			tmp.Close()
			return err
		}
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), d.name(path)); err != nil {
		return err
	}
	d.written += int64(size + 80)
	return nil
}

func (d *indexStore) prune() {
	entries, _ := os.ReadDir(d.dir)
	var files []os.FileInfo
	var total int64
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".building-") {
			_ = os.Remove(filepath.Join(d.dir, e.Name()))
			continue
		}
		if !strings.HasSuffix(e.Name(), ".idx") {
			continue
		}
		if info, err := e.Info(); err == nil {
			files = append(files, info)
			total += info.Size()
		}
	}
	if total < maxIndexStore-(48<<20) {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].ModTime().Before(files[j].ModTime()) })
	for _, f := range files {
		if total <= maxIndexStore*9/10 {
			break
		}
		if os.Remove(filepath.Join(d.dir, f.Name())) == nil {
			total -= f.Size()
		}
	}
	d.mu.Lock()
	clear(d.seen)
	d.mu.Unlock()
}

func (d *indexStore) build(ctx context.Context, path string, f *os.File) (string, error) {
	info, err := f.Stat()
	if err != nil {
		return "stat failed", err
	}
	s := &savedIndex{stamp: indexStamp(path, f, info)}
	if _, err = d.read(path, s.stamp, true); err == nil {
		return "unchanged", nil
	}
	var magic [4]byte
	if _, err = f.ReadAt(magic[:], 0); err != nil {
		return "short input", err
	}
	if magic == [4]byte{0x1a, 0x45, 0xdf, 0xa3} {
		s.video, s.audio, err = mkvremux.Primary(ctx, f, info.Size())
		if err == nil {
			s.times, s.packets, err = mkvremux.BuildIndex(ctx, f, info.Size(), s.video, s.audio)
		}
	} else {
		s.audio = 1
		s.times, err = mp4VideoBoundaries(f, info.Size())
	}
	if ctx.Err() != nil {
		return "interrupted or timed out", ctx.Err()
	}
	if err != nil {
		return "unsupported track layout or timestamps", err
	}
	after, err := f.Stat()
	if err != nil || indexStamp(path, f, after) != s.stamp {
		return "source changed", errRemux
	}
	if err = d.save(path, s); err != nil {
		return "cache write failed", err
	}
	return fmt.Sprintf("saved video=%d audio=%d keyframes=%d packetBytes=%d", s.video, s.audio, max(0, len(s.times)-1), len(s.packets)), nil
}

func (d *indexStore) lookup(ctx context.Context, path string, f *os.File, info os.FileInfo, key remuxKey) (*remuxPlan, bool, error) {
	if d == nil {
		return nil, false, nil
	}
	s, err := d.read(path, indexStamp(path, f, info), false)
	if err != nil {
		// Repair on the next scan, even with an unchanged directory timestamp.
		if !errors.Is(err, os.ErrNotExist) {
			d.log.Addf("warn", "keyframe index %s: corrupt or unreadable, retrying live", indexName(path)[:12])
			if errors.Is(err, errRemux) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
				_ = os.Remove(d.name(path))
				d.mu.Lock()
				delete(d.seen, path)
				d.mu.Unlock()
			}
		}
		return nil, false, nil
	}
	if s.video != key.video || s.audio != key.audio {
		return nil, false, nil
	}
	if key.seconds == 0 && len(s.times) > 0 {
		plan, err := planAudioBoundaries(s.times)
		if err == nil {
			var magic [4]byte
			if _, e := f.ReadAt(magic[:], 0); e == nil && magic == [4]byte{0x1a, 0x45, 0xdf, 0xa3} {
				plan.copyHEVC = mkvremux.IsHEVC(ctx, f, info.Size(), key.video, key.audio)
			}
		}
		return plan, true, err
	}
	if key.seconds != 0 && len(s.packets) > 0 {
		mkv, err := mkvremux.OpenIndex(ctx, f, info, key.seconds, key.video, key.audio, s.packets)
		if err != nil {
			return nil, true, err
		}
		return &remuxPlan{mkv: mkv, durations: mkv.Durations}, true, nil
	}
	return nil, false, nil
}
