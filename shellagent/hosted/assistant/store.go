package assistant

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

// Event types, as consumed by FormFuel's assistant UI.
const (
	EventUser      = "user"
	EventQueued    = "queued"
	EventRunning   = "running"
	EventProgress  = "progress"
	EventMessage   = "message"
	EventCompleted = "completed"
	EventFailed    = "failed"
	EventCancelled = "cancelled"
)

// Event is one durable session event. IDs increase by one per session,
// starting at 1, so clients poll with `after=<last id>`.
type Event struct {
	ID        int64          `json:"id"`
	RunID     string         `json:"runId,omitempty"`
	Type      string         `json:"type"`
	Data      map[string]any `json:"data"`
	CreatedAt string         `json:"createdAt"`
}

func isTerminal(t string) bool {
	return t == EventCompleted || t == EventFailed || t == EventCancelled
}

// sessionMeta is persisted as sessions/<id>/session.json.
type sessionMeta struct {
	ID         string    `json:"id"`
	Owner      Identity  `json:"owner"`
	Title      string    `json:"title"`
	Provider   string    `json:"provider"`
	Purpose    string    `json:"purpose,omitempty"`
	Skills     []string  `json:"skills"`
	AnalysisID string    `json:"analysisId,omitempty"`
	CreatedAt  time.Time `json:"createdAt"`
	UpdatedAt  time.Time `json:"updatedAt"`
	// Native provider session ids, so follow-ups resume the CLI session.
	Native map[string]string `json:"native,omitempty"`
	// requestId -> runId, for idempotent message posts.
	Requests map[string]string `json:"requests,omitempty"`
}

type session struct {
	meta   sessionMeta
	events []Event
	dir    string
	active *run
}

// public is the API view of a session.
func (s *session) public() map[string]any {
	return map[string]any{
		"id":         s.meta.ID,
		"title":      s.meta.Title,
		"provider":   s.meta.Provider,
		"purpose":    s.meta.Purpose,
		"skills":     nonNil(s.meta.Skills),
		"analysisId": s.meta.AnalysisID,
		"createdAt":  s.meta.CreatedAt.UTC().Format(time.RFC3339Nano),
		"updatedAt":  s.meta.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func nonNil(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

var idRE = regexp.MustCompile(`^[a-f0-9]{32}$`)

func newID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func newToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (s *Service) sessionsDir() string { return filepath.Join(s.opts.DataDir, "sessions") }

// load reads persisted sessions and fails runs interrupted by a restart.
func (s *Service) load() error {
	entries, err := os.ReadDir(s.sessionsDir())
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !idRE.MatchString(e.Name()) {
			continue
		}
		dir := filepath.Join(s.sessionsDir(), e.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "session.json"))
		if err != nil {
			s.logf("warn", "assistant: skipping session "+e.Name()+": "+err.Error())
			continue
		}
		sess := &session{dir: dir}
		if err := json.Unmarshal(raw, &sess.meta); err != nil || sess.meta.ID != e.Name() {
			s.logf("warn", "assistant: skipping unreadable session "+e.Name())
			continue
		}
		sess.events, err = readEvents(filepath.Join(dir, "events.jsonl"))
		if err != nil {
			s.logf("warn", "assistant: session "+e.Name()+" events: "+err.Error())
		}
		open := map[string]bool{}
		var order []string
		for _, ev := range sess.events {
			if ev.RunID == "" {
				continue
			}
			if isTerminal(ev.Type) {
				delete(open, ev.RunID)
			} else if !open[ev.RunID] {
				open[ev.RunID] = true
				order = append(order, ev.RunID)
			}
		}
		for _, runID := range order {
			if open[runID] {
				_, _ = s.appendEvent(sess, runID, EventFailed, map[string]any{"error": "The server restarted before this answer finished."})
			}
		}
		s.sessions[sess.meta.ID] = sess
	}
	return nil
}

func readEvents(path string) ([]Event, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 16<<20)
	for sc.Scan() {
		var ev Event
		if json.Unmarshal(sc.Bytes(), &ev) == nil && ev.ID > 0 {
			out = append(out, ev)
		}
	}
	return out, sc.Err()
}

// saveMeta atomically writes session.json. Caller holds s.mu.
func (s *Service) saveMeta(sess *session) error {
	b, err := json.MarshalIndent(sess.meta, "", " ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(sess.dir, "session.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(sess.dir, "session.json"))
}

// appendEvent records an event in memory and on disk. Caller holds s.mu
// (or is single-threaded during load).
func (s *Service) appendEvent(sess *session, runID, typ string, data map[string]any) (Event, error) {
	if data == nil {
		data = map[string]any{}
	}
	var next int64 = 1
	if n := len(sess.events); n > 0 {
		next = sess.events[n-1].ID + 1
	}
	ev := Event{ID: next, RunID: runID, Type: typ, Data: data, CreatedAt: s.opts.Now().UTC().Format(time.RFC3339Nano)}
	sess.events = append(sess.events, ev)
	sess.meta.UpdatedAt = s.opts.Now()
	b, err := json.Marshal(ev)
	if err != nil {
		return ev, err
	}
	f, err := os.OpenFile(filepath.Join(sess.dir, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		s.logf("error", "assistant: persist event: "+err.Error())
		return ev, err
	}
	defer f.Close()
	_, err = f.Write(append(b, '\n'))
	return ev, err
}

func (s *Service) createSession(owner Identity, provider, title, purpose, analysisID string, skills []string) (*session, error) {
	id := newID()
	dir := filepath.Join(s.sessionsDir(), id)
	if err := os.MkdirAll(filepath.Join(dir, "work"), 0o700); err != nil {
		return nil, err
	}
	now := s.opts.Now()
	sess := &session{dir: dir, meta: sessionMeta{
		ID: id, Owner: owner, Title: title, Provider: provider, Purpose: purpose, Skills: skills,
		AnalysisID: analysisID, CreatedAt: now, UpdatedAt: now,
	}}
	if err := s.saveMeta(sess); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	s.sessions[id] = sess
	return sess, nil
}
