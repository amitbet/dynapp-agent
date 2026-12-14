package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Skill scopes both advertised MCP tools and direct calls.
type Skill struct {
	ID           string   `json:"id"`
	Description  string   `json:"description"`
	Instructions string   `json:"instructions"`
	Tools        []string `json:"tools"`
}

// Turn is built from the authenticated session. Context and imageId are
// untrusted client data, never host paths or authorized blob references.
type Turn struct {
	Text       string          `json:"text"`
	SessionID  string          `json:"sessionId"`
	RunID      string          `json:"runId"`
	Purpose    string          `json:"purpose"`
	Skills     []string        `json:"skills"`
	AnalysisID string          `json:"analysisId"`
	Provider   string          `json:"provider"`
	Context    json.RawMessage `json:"context,omitempty"`
	ImageID    string          `json:"imageId,omitempty"`
}
type Plan struct {
	Ephemeral    bool
	Instructions string
	Model        string
	Effort       string
	Images       []string
	Schema       json.RawMessage
}
type turnKey struct{}

func TurnFrom(ctx context.Context) Turn { v, _ := ctx.Value(turnKey{}).(Turn); return v }

func (s *Service) validSkills(ids []string) bool {
	if len(s.opts.Skills) == 0 {
		return true
	}
	if len(ids) == 0 || len(ids) > len(s.opts.Skills) {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			return false
		}
		for _, skill := range s.opts.Skills {
			if skill.ID == id {
				seen[id] = true
				break
			}
		}
		if !seen[id] {
			return false
		}
	}
	return true
}
func (s *Service) toolsFor(r *run) []Tool {
	all := s.opts.Runner.Tools()
	if len(s.opts.Skills) == 0 {
		return all
	}
	var tools []Tool
	for _, tool := range all {
		for _, skill := range s.opts.Skills {
			if contains(r.turn.Skills, skill.ID) && contains(skill.Tools, tool.Name) {
				tools = append(tools, tool)
				break
			}
		}
	}
	return tools
}

var modelID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

func (s *Service) prepare(r *run) error {
	if s.opts.Prepare != nil {
		plan, err := s.opts.Prepare(r.ctx, r.user, r.turn)
		if err != nil {
			return err
		}
		r.plan = plan
	}
	if r.turn.ImageID != "" && len(r.plan.Images) == 0 {
		return errors.New("image not authorized or unavailable")
	}
	if len(r.plan.Images) > 4 || (len(r.plan.Images) > 0 && s.opts.Image == nil) {
		return errors.New("invalid image attachments")
	}
	if r.plan.Model != "" && !modelID.MatchString(r.plan.Model) {
		return errors.New("invalid model")
	}
	if r.plan.Effort != "" && !contains([]string{"low", "medium", "high", "xhigh"}, r.plan.Effort) {
		return errors.New("invalid reasoning effort")
	}
	if string(r.plan.Schema) == "null" {
		r.plan.Schema = nil
	}
	if len(r.plan.Schema) > 0 && (len(r.plan.Schema) > 256<<10 || r.plan.Schema[0] != '{') {
		return errors.New("invalid output schema")
	}
	r.instructions = s.opts.Instructions
	for _, skill := range s.opts.Skills {
		if contains(r.turn.Skills, skill.ID) {
			r.instructions += "\n" + skill.Instructions
		}
	}
	if r.plan.Instructions != "" {
		r.instructions += "\n" + r.plan.Instructions
	}
	return nil
}

func (s *Service) turnArgs(r *run, dir, prompt string) ([]string, string, error) {
	var args []string
	if r.plan.Ephemeral {
		if r.provider == ProviderCodex {
			args = append(args, "--ephemeral")
		} else {
			args = append(args, "--no-session-persistence")
		}
	}
	if r.plan.Model != "" {
		args = append(args, "--model", r.plan.Model)
	}
	if r.plan.Effort != "" {
		if r.provider == ProviderCodex {
			args = append(args, "-c", "model_reasoning_effort="+tomlString(r.plan.Effort))
		} else {
			args = append(args, "--effort", r.plan.Effort)
		}
	}
	if len(r.plan.Schema) > 0 {
		if r.provider == ProviderCodex {
			path := filepath.Join(dir, "schema.json")
			if err := os.WriteFile(path, r.plan.Schema, 0600); err != nil {
				return nil, "", err
			}
			args = append(args, "--output-schema", path)
		} else {
			args = append(args, "--json-schema", string(r.plan.Schema))
		}
	}
	content := []any{map[string]any{"type": "text", "text": prompt}}
	for i, key := range r.plan.Images {
		data, err := s.opts.Image(key)
		if err != nil {
			return nil, "", errors.New("cannot load image")
		}
		mime := http.DetectContentType(data)
		ext := map[string]string{"image/jpeg": "jpg", "image/png": "png", "image/webp": "webp"}[mime]
		if ext == "" || len(data) > 16<<20 {
			return nil, "", errors.New("unsupported image")
		}
		if r.provider == ProviderCodex {
			path := filepath.Join(dir, fmt.Sprintf("image-%d.%s", i, ext))
			if err := os.WriteFile(path, data, 0600); err != nil {
				return nil, "", err
			}
			args = append(args, "--image", path)
		} else {
			content = append(content, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": mime, "data": data}})
		}
	}
	if r.provider == ProviderClaude && len(content) > 1 {
		b, _ := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}})
		args = append(args, "--input-format", "stream-json")
		prompt = string(b) + "\n"
	}
	return args, prompt, nil
}

// Server events are namespaced and cannot impersonate host lifecycle events.
func (s *Service) toolResult(r *run, raw json.RawMessage) json.RawMessage {
	var envelope struct {
		Events []struct {
			Name string
			Data map[string]any
		} `json:"$events"`
		Result json.RawMessage `json:"$result"`
	}
	if len(raw) > 256<<10 || json.Unmarshal(raw, &envelope) != nil || envelope.Result == nil || envelope.Events == nil {
		return raw
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess := s.sessions[r.turn.SessionID]
	if sess != nil && sess.active == r && r.ctx.Err() == nil {
		for i, e := range envelope.Events {
			if i >= 16 {
				break
			}
			if modelID.MatchString(e.Name) && !strings.ContainsAny(e.Name, "/:") {
				_, _ = s.appendEvent(sess, r.id, "server."+e.Name, e.Data)
			}
		}
	}
	return envelope.Result
}
