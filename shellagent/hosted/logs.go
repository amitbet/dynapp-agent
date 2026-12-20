package hosted

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	logRingSize       = 2000
	logRotateBytes    = 5 << 20
	logKeepRotated    = 2
	maxLogMessageSize = 8 << 10
	defaultLogLimit   = 200
	maxLogLimit       = 2000
)

// LogEntry is one server log line.
type LogEntry struct {
	Seq     int64  `json:"seq"`
	Time    int64  `json:"time"` // unix milliseconds
	Level   string `json:"level"`
	Message string `json:"message"`
}

// serverLog keeps the last logRingSize entries in memory and appends every
// entry to logs/server.log, rotated at 5 MB (server.log.1, server.log.2).
type serverLog struct {
	mu      sync.Mutex
	path    string
	ring    []LogEntry
	start   int // index of the oldest entry in ring when full
	nextSeq int64
	file    *os.File
	size    int64
	now     func() time.Time
	// rotateAt overrides logRotateBytes (tests).
	rotateAt int64
}

func newServerLog(path string) *serverLog {
	l := &serverLog{path: path, nextSeq: 1, now: time.Now, rotateAt: logRotateBytes}
	l.loadTail()
	return l
}

func normalizeLevel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "debug":
		return "debug"
	case "warn", "warning":
		return "warn"
	case "error":
		return "error"
	}
	return "info"
}

// loadTail seeds the ring from the existing log file so logs survive an
// agent restart.
func (l *serverLog) loadTail() {
	var entries []LogEntry
	for _, name := range []string{l.path + ".1", l.path} {
		file, err := os.Open(name)
		if err != nil {
			continue
		}
		scanner := bufio.NewScanner(file)
		scanner.Buffer(make([]byte, 64<<10), 1<<20)
		for scanner.Scan() {
			var entry LogEntry
			if json.Unmarshal(scanner.Bytes(), &entry) == nil && entry.Message != "" {
				entries = append(entries, entry)
				if len(entries) > logRingSize*2 {
					entries = append([]LogEntry(nil), entries[len(entries)-logRingSize:]...)
				}
			}
		}
		file.Close()
	}
	if len(entries) > logRingSize {
		entries = entries[len(entries)-logRingSize:]
	}
	for _, entry := range entries {
		entry.Seq = l.nextSeq
		l.nextSeq++
		l.push(entry)
	}
}

func (l *serverLog) push(entry LogEntry) {
	if len(l.ring) < logRingSize {
		l.ring = append(l.ring, entry)
		return
	}
	l.ring[l.start] = entry
	l.start = (l.start + 1) % logRingSize
}

// Add appends one entry and returns it.
func (l *serverLog) Add(level, message string) LogEntry {
	if len(message) > maxLogMessageSize {
		message = message[:maxLogMessageSize] + "…"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := LogEntry{Seq: l.nextSeq, Time: l.now().UnixMilli(), Level: normalizeLevel(level), Message: message}
	l.nextSeq++
	l.push(entry)
	l.writeLocked(entry)
	return entry
}

// Addf is Add with formatting.
func (l *serverLog) Addf(level, format string, args ...any) {
	l.Add(level, fmt.Sprintf(format, args...))
}

func (l *serverLog) writeLocked(entry LogEntry) {
	if l.path == "" {
		return
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	line = append(line, '\n')
	if l.file == nil {
		if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
			return
		}
		file, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		info, _ := file.Stat()
		if info != nil {
			l.size = info.Size()
		}
		l.file = file
	}
	if l.size > 0 && l.size+int64(len(line)) > l.rotateAt {
		l.rotateLocked()
		if l.file == nil {
			return
		}
	}
	n, _ := l.file.Write(line)
	l.size += int64(n)
}

func (l *serverLog) rotateLocked() {
	_ = l.file.Close()
	l.file = nil
	for i := logKeepRotated; i >= 1; i-- {
		from := l.path
		if i > 1 {
			from = fmt.Sprintf("%s.%d", l.path, i-1)
		}
		to := fmt.Sprintf("%s.%d", l.path, i)
		_ = os.Remove(to)
		_ = os.Rename(from, to)
	}
	file, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	l.file = file
	l.size = 0
}

// Since returns up to limit entries with seq > after and the seq to pass
// next time.
func (l *serverLog) Since(after int64, limit int) ([]LogEntry, int64) {
	if limit <= 0 {
		limit = defaultLogLimit
	}
	if limit > maxLogLimit {
		limit = maxLogLimit
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if after >= l.nextSeq {
		// The agent restarted and sequence numbers began again.
		after = 0
	}
	result := []LogEntry{}
	next := after
	for i := 0; i < len(l.ring); i++ {
		entry := l.ring[(l.start+i)%len(l.ring)]
		if entry.Seq <= after {
			continue
		}
		if len(result) >= limit {
			break
		}
		result = append(result, entry)
		next = entry.Seq
	}
	return result, next
}

// Close stops writing to disk and closes the log file.
func (l *serverLog) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.path = ""
	if l.file != nil {
		_ = l.file.Close()
		l.file = nil
	}
}
