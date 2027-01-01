package hosted

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

const CapSettings = "settings.v1"

// SettingsPanel is a management call directly to the installed guest. Neither
// the path nor the management context can be supplied by an HTTP client.
func (m *Manager) SettingsPanel(storeID, instanceID string, submission any) (any, error) {
	s, err := m.get(storeID)
	if err != nil {
		return nil, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.Lock()
	entry := s.entryLocked()
	public := s.public
	s.mu.Unlock()
	if !entry.SettingsPanel || instanceID == "" || instanceID != entry.InstanceID || entry.Status != StatusRunning {
		return nil, errors.New("reload settings for the running server")
	}
	method := "GET"
	var body []byte
	if submission != nil {
		fields, ok := submission.(map[string]any)
		if !ok {
			return nil, errors.New("settings submission must be an object")
		}
		body, err = json.Marshal(fields)
		if err != nil || len(body) > 256<<10 {
			return nil, errors.New("invalid or oversized settings submission")
		}
		method = "POST"
	}
	req, _ := http.NewRequest(method, "http://localhost/DynApp/Settings", nil)
	req.Header.Set("Content-Type", "application/json")
	ctx := s.callContext(nil, false, randomID())
	ctx["api"] = "dynapp:settings"
	raw, err := s.call("handle", map[string]any{"req": jsRequest(req, body, false), "ctx": ctx})
	if err != nil {
		return nil, errors.New("settings handler failed")
	}
	var reply struct {
		Status int
		Body   string
		JSON   json.RawMessage
	}
	if len(raw) > 2<<20 || json.Unmarshal(raw, &reply) != nil {
		return nil, errors.New("invalid settings response")
	}
	if reply.Status != 0 && (reply.Status < 200 || reply.Status >= 300) {
		if reply.Status == 400 && len(reply.Body) > 0 && len(reply.Body) < 512 {
			return nil, errors.New(reply.Body)
		}
		return nil, errors.New("server rejected the settings request")
	}
	if submission != nil {
		return map[string]bool{"saved": true}, nil
	}
	if reply.Body != "" {
		reply.JSON = json.RawMessage(reply.Body)
	}
	var panel map[string]any
	if json.Unmarshal(reply.JSON, &panel) != nil || panel == nil {
		return nil, errors.New("invalid settings schema")
	}
	var addresses []string
	if public != nil {
		addresses = public.addresses()
	}
	return map[string]any{"panel": panel, "addresses": addresses, "instanceId": instanceID}, nil
}

// A stale dashboard link must not open another hosted installation.
func dashboardHandler(instance string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		target := r.URL.Query().Get("path")
		u, err := url.Parse(target)
		if r.Method != "GET" || r.URL.Path != "/.dynapp/open/"+instance || err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(u.Path, "/") || strings.HasPrefix(u.Path, "//") || strings.ContainsAny(u.Path, "\\\r\n") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Location", u.String())
		w.WriteHeader(http.StatusFound)
	}
}
