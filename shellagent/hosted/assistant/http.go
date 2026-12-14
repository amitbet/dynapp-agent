package assistant

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	pageSize     = 100
	maxBodyBytes = 1 << 20
	maxTextRunes = 32000
)

// Handler serves `/v1/assistant/*` (identity required, see WithIdentity) and
// `/_mcp/{token}` (run-token authenticated).
func (s *Service) Handler() http.Handler { return s.mux }

// MCPHandler serves only `/_mcp/{token}`.
func (s *Service) MCPHandler() http.Handler { return http.HandlerFunc(s.serveMCP) }

func (s *Service) routes() {
	m := http.NewServeMux()
	m.HandleFunc("GET /v1/assistant/providers", s.authed(s.handleProviders))
	m.HandleFunc("GET /v1/assistant/sessions", s.authed(s.handleListSessions))
	m.HandleFunc("POST /v1/assistant/sessions", s.authed(s.handleCreateSession))
	m.HandleFunc("GET /v1/assistant/sessions/{id}", s.authed(s.handleGetSession))
	m.HandleFunc("DELETE /v1/assistant/sessions/{id}", s.authed(s.handleDeleteSession))
	m.HandleFunc("POST /v1/assistant/sessions/{id}/messages", s.authed(s.handleMessage(false)))
	m.HandleFunc("POST /v1/assistant/sessions/{id}/redirect", s.authed(s.handleMessage(true)))
	m.HandleFunc("GET /v1/assistant/sessions/{id}/events", s.authed(s.handleEvents))
	m.HandleFunc("DELETE /v1/assistant/sessions/{id}/runs/{runId}", s.authed(s.handleCancel))
	m.HandleFunc("/v1/assistant/", s.authed(func(w http.ResponseWriter, r *http.Request, _ Identity) {
		if s.opts.Fallback != nil {
			s.opts.Fallback.ServeHTTP(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "not found")
	}))
	m.HandleFunc("/_mcp/{token}", s.serveMCP)
	s.mux = m
}

type authedHandler func(http.ResponseWriter, *http.Request, Identity)

func (s *Service) authed(h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := IdentityFrom(r.Context())
		if !ok {
			writeError(w, http.StatusUnauthorized, "sign in required")
			return
		}
		h(w, r, id)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}

func readBody(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return false
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return true
	}
	if err := json.Unmarshal(b, v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return false
	}
	return true
}

// owned returns the caller's session or writes 404. Caller holds s.mu.
func (s *Service) owned(w http.ResponseWriter, r *http.Request, user Identity) *session {
	sess := s.sessions[r.PathValue("id")]
	if sess == nil || sess.meta.Owner.Sub != user.Sub {
		writeError(w, http.StatusNotFound, "session not found")
		return nil
	}
	return sess
}

func (s *Service) handleProviders(w http.ResponseWriter, r *http.Request, _ Identity) {
	writeJSON(w, http.StatusOK, map[string]any{"providers": s.providerList(r.Context()), "skills": append([]Skill{}, s.opts.Skills...)})
}

func (s *Service) handleListSessions(w http.ResponseWriter, r *http.Request, user Identity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	for _, sess := range s.sessions {
		if sess.meta.Owner.Sub == user.Sub {
			out = append(out, sess.public())
		}
	}
	// Newest first.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j]["createdAt"].(string) > out[j-1]["createdAt"].(string); j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

type createBody struct {
	Provider   string   `json:"provider"`
	Title      string   `json:"title"`
	Purpose    string   `json:"purpose"`
	Skills     []string `json:"skills"`
	AnalysisID string   `json:"analysisId"`
}

func (s *Service) handleCreateSession(w http.ResponseWriter, r *http.Request, user Identity) {
	var body createBody
	if !readBody(w, r, &body) {
		return
	}
	if body.Skills == nil && len(s.opts.Skills) > 0 {
		body.Skills = []string{body.Purpose}
	}
	if !s.validSkills(body.Skills) {
		writeError(w, 400, "invalid skills")
		return
	}
	provider := body.Provider
	if provider == "" {
		provider = s.defaultProvider()
	} else if !contains(s.allowed, provider) {
		writeError(w, http.StatusBadRequest, "unsupported provider "+strconv.Quote(provider))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		writeError(w, http.StatusServiceUnavailable, "assistant is stopping")
		return
	}
	sess, err := s.createSession(user, provider, clip(body.Title, 120), clip(body.Purpose, 40), clip(body.AnalysisID, 128), body.Skills)
	if err != nil {
		s.logf("error", "assistant: create session: "+err.Error())
		writeError(w, http.StatusInternalServerError, "could not create the session")
		return
	}
	writeJSON(w, http.StatusOK, sess.public())
}

func (s *Service) handleGetSession(w http.ResponseWriter, r *http.Request, user Identity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess := s.owned(w, r, user); sess != nil {
		out := sess.public()
		if sess.active != nil {
			out["activeRunId"] = sess.active.id
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Service) handleDeleteSession(w http.ResponseWriter, r *http.Request, user Identity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.owned(w, r, user)
	if sess == nil {
		return
	}
	if sess.active != nil {
		writeError(w, http.StatusConflict, "stop the current answer before deleting this chat")
		return
	}
	if s.opts.DeleteSession != nil {
		if err := s.opts.DeleteSession(user, sess.meta.ID); err != nil {
			writeError(w, 500, "could not remove server session data")
			return
		}
	}
	if err := os.RemoveAll(sess.dir); err != nil {
		s.logf("error", "assistant: delete session: "+err.Error())
		writeError(w, http.StatusInternalServerError, "could not delete the session")
		return
	}
	delete(s.sessions, sess.meta.ID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

type messageBody struct {
	Context   json.RawMessage `json:"context"`
	ImageID   string          `json:"imageId"`
	Skills    []string        `json:"skills"`
	RequestID string          `json:"requestId"`
	Text      string          `json:"text"`
	Provider  string          `json:"provider"`
}

func (s *Service) handleMessage(redirect bool) authedHandler {
	return func(w http.ResponseWriter, r *http.Request, user Identity) {
		var body messageBody
		if !readBody(w, r, &body) {
			return
		}
		body.Text = strings.TrimSpace(body.Text)
		switch {
		case body.RequestID == "" || len(body.RequestID) > 128:
			writeError(w, http.StatusBadRequest, "requestId is required")
			return
		case body.Text == "":
			writeError(w, http.StatusBadRequest, "text is required")
			return
		case utf8.RuneCountInString(body.Text) > maxTextRunes:
			writeError(w, http.StatusRequestEntityTooLarge, "message is too long")
			return
		case body.Provider != "" && !contains(s.allowed, body.Provider):
			writeError(w, http.StatusBadRequest, "unsupported provider "+strconv.Quote(body.Provider))
			return
		}
		runID, status, code, msg := s.submit(r.PathValue("id"), user, body, redirect)
		if code != 0 {
			writeError(w, code, msg)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"runId": runID, "status": status})
	}
}

func (s *Service) handleEvents(w http.ResponseWriter, r *http.Request, user Identity) {
	after := int64(0)
	if v := r.URL.Query().Get("after"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "invalid after")
			return
		}
		after = n
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.owned(w, r, user)
	if sess == nil {
		return
	}
	// IDs are dense from 1, but search rather than index to tolerate gaps.
	lo, hi := 0, len(sess.events)
	for lo < hi {
		mid := (lo + hi) / 2
		if sess.events[mid].ID <= after {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	page := sess.events[lo:min(lo+pageSize, len(sess.events))]
	out := make([]Event, len(page))
	copy(out, page)
	next := after
	if len(out) > 0 {
		next = out[len(out)-1].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out, "next": next})
}

func (s *Service) handleCancel(w http.ResponseWriter, r *http.Request, user Identity) {
	runID := r.PathValue("runId")
	s.mu.Lock()
	sess := s.owned(w, r, user)
	if sess == nil {
		s.mu.Unlock()
		return
	}
	known := false
	for _, ev := range sess.events {
		if ev.RunID == runID {
			known = true
			break
		}
	}
	active := sess.active
	s.mu.Unlock()
	if !known {
		writeError(w, http.StatusNotFound, "run not found")
		return
	}
	if active == nil || active.id != runID {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "finished"})
		return
	}
	active.cancel(errCancelled)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "cancelling"})
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

var errNotFound = errors.New("session not found")
