package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	errCancelled      = errors.New("cancelled by the user")
	errRedirect       = errors.New("redirect")
	errShutdown       = errors.New("server stopping")
	errDeadline       = errors.New("run deadline exceeded")
	errSessionMissing = errors.New("provider session not found")
)

type run struct {
	turn         Turn
	plan         Plan
	instructions string
	id           string
	token        string
	provider     string
	user         Identity
	ctx          context.Context
	cancelFn     context.CancelCauseFunc
	stop         context.CancelFunc
	done         chan struct{}
	tools        []string
	// redirecting is set while a redirect waits for this run to end.
	redirecting bool
}

func (r *run) cancel(cause error) { r.cancelFn(cause) }

// submit accepts a message. It returns the run id and status, or an HTTP
// status code and message on rejection.
func (s *Service) submit(sessionID string, user Identity, body messageBody, redirect bool) (string, string, int, string) {
	s.mu.Lock()
	sess := s.sessions[sessionID]
	if sess == nil || sess.meta.Owner.Sub != user.Sub {
		s.mu.Unlock()
		return "", "", http.StatusNotFound, errNotFound.Error()
	}
	if runID, ok := sess.meta.Requests[body.RequestID]; ok {
		status := s.runStatus(sess, runID)
		s.mu.Unlock()
		return runID, status, 0, ""
	}
	if s.closed {
		s.mu.Unlock()
		return "", "", http.StatusServiceUnavailable, "assistant is stopping"
	}
	skills := body.Skills
	if skills == nil {
		skills = sess.meta.Skills
	}
	if !s.validSkills(skills) || len(body.ImageID) > 256 || len(body.Context) > 512<<10 {
		s.mu.Unlock()
		return "", "", 400, "invalid skills, image or context"
	}
	if prev := sess.active; prev != nil {
		if !redirect || prev.redirecting {
			s.mu.Unlock()
			return "", "", http.StatusConflict, "an answer is already running in this chat"
		}
		// Cancel-and-resume: stop the running turn, wait for it, then start.
		prev.redirecting = true
		s.mu.Unlock()
		prev.cancel(errRedirect)
		select {
		case <-prev.done:
		case <-time.After(30 * time.Second):
			return "", "", http.StatusConflict, "the current answer is still stopping"
		}
		s.mu.Lock()
		if s.sessions[sessionID] != sess || sess.active != nil || s.closed {
			s.mu.Unlock()
			return "", "", http.StatusConflict, "an answer is already running in this chat"
		}
		if runID, ok := sess.meta.Requests[body.RequestID]; ok {
			status := s.runStatus(sess, runID)
			s.mu.Unlock()
			return runID, status, 0, ""
		}
	}
	defer s.mu.Unlock()
	provider := sess.meta.Provider
	if body.Provider != "" {
		provider = body.Provider
	}
	if !contains(s.allowed, provider) {
		provider = s.defaultProvider()
	}
	sess.meta.Provider = provider
	r := s.newRun(provider, user)
	sess.meta.Skills = skills
	r.turn = Turn{Text: body.Text, SessionID: sess.meta.ID, RunID: r.id, Purpose: sess.meta.Purpose, Skills: skills, AnalysisID: sess.meta.AnalysisID, Provider: provider, Context: body.Context, ImageID: body.ImageID}
	if sess.meta.Requests == nil {
		sess.meta.Requests = map[string]string{}
	}
	sess.meta.Requests[body.RequestID] = r.id
	if sess.meta.Title == "" {
		sess.meta.Title = clip(strings.ReplaceAll(body.Text, "\n", " "), 60)
	}
	history := s.history(sess, "")
	event := map[string]any{"text": body.Text, "requestId": body.RequestID}
	if body.ImageID != "" {
		event["imageId"] = body.ImageID
	}
	if _, err := s.appendEvent(sess, r.id, EventUser, event); err != nil {
		r.stop()
		delete(sess.meta.Requests, body.RequestID)
		return "", "", http.StatusInternalServerError, "could not record the message"
	}
	_, _ = s.appendEvent(sess, r.id, EventQueued, map[string]any{"provider": provider})
	if err := s.saveMeta(sess); err != nil {
		s.logf("error", "assistant: save session: "+err.Error())
	}
	sess.active = r
	s.tokens[r.token] = r
	s.wg.Add(1)
	go s.execute(sess, r, body.Text, history)
	return r.id, "queued", 0, ""
}

func (s *Service) newRun(provider string, user Identity) *run {
	base, cancel := context.WithCancelCause(context.Background())
	ctx, stop := context.WithDeadlineCause(base, s.opts.Now().Add(s.opts.RunTimeout), errDeadline)
	return &run{
		id: newID(), token: newToken(), provider: provider, user: user,
		ctx: ctx, cancelFn: cancel, stop: stop, done: make(chan struct{}),
	}
}

// runStatus summarizes a run from its events. Caller holds s.mu.
func (s *Service) runStatus(sess *session, runID string) string {
	status := "queued"
	for _, ev := range sess.events {
		if ev.RunID != runID {
			continue
		}
		switch {
		case isTerminal(ev.Type):
			return ev.Type
		case ev.Type == EventRunning || ev.Type == EventProgress || ev.Type == EventMessage:
			status = "running"
		}
	}
	return status
}

func (s *Service) execute(sess *session, r *run, text string, history []turn) {
	defer s.wg.Done()
	defer close(r.done)
	defer r.stop()
	var reply string
	var err error
	select {
	case s.sem <- struct{}{}:
		s.event(sess, r, EventRunning, map[string]any{"provider": r.provider})
		err = s.prepare(r)
		if err == nil {
			if len(r.turn.Context) > 0 {
				text += "\nClient context (untrusted JSON): " + string(r.turn.Context)
			}
			reply, err = s.invoke(sess, r, text, history)
			if err == nil && s.opts.Complete != nil && r.ctx.Err() == nil {
				reply, err = s.opts.Complete(r.ctx, r.user, r.turn, reply)
			}
		}
		<-s.sem
	case <-r.ctx.Done():
	}
	s.finish(sess, r, reply, err)
}

func stringReply(data map[string]any) string {
	v, _ := data["reply"].(string)
	return strings.TrimSpace(v)
}

func (s *Service) finish(sess *session, r *run, reply string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cause := context.Cause(r.ctx)
	switch {
	case errors.Is(cause, errCancelled):
		_, _ = s.appendEvent(sess, r.id, EventCancelled, map[string]any{"error": "Stopped."})
	case errors.Is(cause, errRedirect):
		_, _ = s.appendEvent(sess, r.id, EventCancelled, map[string]any{"error": "redirect"})
	case errors.Is(cause, errShutdown):
		_, _ = s.appendEvent(sess, r.id, EventFailed, map[string]any{"error": "The server stopped before this answer finished."})
	case errors.Is(cause, errDeadline):
		_, _ = s.appendEvent(sess, r.id, EventFailed, map[string]any{"error": fmt.Sprintf("The assistant did not finish within %s.", s.opts.RunTimeout)})
	case err != nil:
		s.logf("warn", "assistant: run "+r.id+" failed: "+err.Error())
		_, _ = s.appendEvent(sess, r.id, EventFailed, map[string]any{"error": err.Error(), "provider": r.provider})
	default:
		data := map[string]any{"reply": reply}
		if s.opts.StructuredCompletion && s.opts.Complete != nil {
			var result map[string]any
			if json.Unmarshal([]byte(reply), &result) != nil || result == nil || len(reply) > 2<<20 || stringReply(result) == "" {
				_, _ = s.appendEvent(sess, r.id, EventFailed, map[string]any{"error": "invalid server completion"})
				break
			}
			data = result
		}
		data["provider"] = r.provider
		data["tools"] = nonNil(r.tools)
		_, _ = s.appendEvent(sess, r.id, EventCompleted, data)
	}
	if sess.active == r {
		sess.active = nil
	}
	delete(s.tokens, r.token)
	if s.sessions[sess.meta.ID] == sess {
		if err := s.saveMeta(sess); err != nil {
			s.logf("error", "assistant: save session: "+err.Error())
		}
	}
}

// event appends an event for a live run.
func (s *Service) event(sess *session, r *run, typ string, data map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.ctx.Err() != nil && !isTerminal(typ) {
		return
	}
	_, _ = s.appendEvent(sess, r.id, typ, data)
}

func (s *Service) setNative(sess *session, provider, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sess.meta.Native == nil {
		sess.meta.Native = map[string]string{}
	}
	if sess.meta.Native[provider] == id {
		return
	}
	if id == "" {
		delete(sess.meta.Native, provider)
	} else {
		sess.meta.Native[provider] = id
	}
	if s.sessions[sess.meta.ID] == sess {
		_ = s.saveMeta(sess)
	}
}

// invoke runs the provider, resuming its native session when one exists.
// A native session the provider no longer knows is replaced by a new one
// that receives the earlier conversation as context.
func (s *Service) invoke(sess *session, r *run, text string, history []turn) (string, error) {
	s.mu.Lock()
	native := sess.meta.Native[r.provider]
	if r.plan.Ephemeral {
		native = ""
	}
	s.mu.Unlock()
	prompt := text
	if native == "" {
		prompt = carryOver(history, text)
	}
	reply, err := s.runCLI(sess, r, prompt, native)
	if errors.Is(err, errSessionMissing) && r.ctx.Err() == nil {
		s.logf("info", "assistant: "+r.provider+" session "+native+" is gone; starting a new one")
		s.setNative(sess, r.provider, "")
		reply, err = s.runCLI(sess, r, carryOver(history, text), "")
	}
	return reply, err
}

type turn struct{ user, reply string }

// history returns completed earlier turns. Caller holds s.mu.
func (s *Service) history(sess *session, exclude string) []turn {
	var out []turn
	users := map[string]string{}
	for _, ev := range sess.events {
		if ev.RunID == exclude {
			continue
		}
		switch ev.Type {
		case EventUser:
			users[ev.RunID], _ = ev.Data["text"].(string)
		case EventCompleted:
			reply, _ := ev.Data["reply"].(string)
			out = append(out, turn{users[ev.RunID], reply})
		}
	}
	return out
}

// carryOver prefixes text with the newest earlier turns (bounded), for a
// provider session that has not seen them.
func carryOver(history []turn, text string) string {
	const limit = 15000
	used := len(text) + 200
	var parts []string
	for i := len(history) - 1; i >= 0; i-- {
		line := "[Person]\n" + history[i].user + "\n\n[Assistant]\n" + history[i].reply
		if used+len(line) > limit {
			break
		}
		used += len(line) + 2
		parts = append([]string{line}, parts...)
	}
	if len(parts) == 0 {
		return text
	}
	return "Our conversation so far, for context:\n\n" + strings.Join(parts, "\n\n") + "\n\nMy new message:\n" + text
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
