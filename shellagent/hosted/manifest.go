package hosted

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/amitbet/dynapp-agent/shellagent/connect"
)

// Server permissions a package may declare in server.permissions.
const (
	PermStore   = "server.store"
	PermBlobs   = "server.blobs"
	PermSecrets = "server.secrets"
	PermAgent   = "server.agent"
	PermJobs    = "server.jobs"
	PermSubmit  = "server.agent.submit"
	PermNet     = "server.net"
	// PermHTTP opens a public, self-authenticated listener (server.http).
	PermHTTP = "server.http"
	// PermFiles grants read-only access to owner-chosen folders.
	PermFiles = "server.files"
	// PermMedia runs host ffprobe/ffmpeg on files under server.files roots.
	PermMedia = "server.media"
	// PermDisk is a private, quota-limited read-write folder mounted at
	// /data in Wasm guests (disk.v1, wasi_write.go).
	PermDisk = "server.disk"
)

const (
	defaultBlobQuotaMB = 1024
	maxConfigFields    = 32
	minReasonLength    = 20
)

var (
	apiIDPattern     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}/[a-z0-9][a-z0-9._-]{0,63}$`)
	configKeyPattern = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,39}$`)
	entrySegment     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// API is one entry of server.provides.
type API struct {
	API string `json:"api"`
	V   int    `json:"v"`
}

// Permission is one entry of server.permissions.
type Permission struct {
	Permission string   `json:"permission"`
	Reason     string   `json:"reason"`
	QuotaMB    int      `json:"quotaMB,omitempty"`
	Providers  []string `json:"providers,omitempty"`
	Connect    []string `json:"connect,omitempty"`
	// ConfigKeys (server.net) name owner-set string config entries whose
	// URLs are extra allowed destinations (net.ownerOrigins).
	ConfigKeys []string `json:"configKeys,omitempty"`
	// ConfigKey (server.files) names the `paths` config entry that lists
	// the owner-approved folders.
	ConfigKey string `json:"configKey,omitempty"`
	// Watch (server.files) reports changes under the roots (fs.watch).
	Watch bool `json:"watch,omitempty"`
	// Write (server.files) mounts the roots read-write in Wasm guests.
	Write bool `json:"write,omitempty"`
	// Transcode (server.media) also allows transcode responses.
	Transcode bool `json:"transcode,omitempty"`
	// Databases (server.store) names extra SQLite databases (db.v2).
	Databases []string `json:"databases,omitempty"`
}

// ConfigField is one entry of server.config.
type ConfigField struct {
	Key     string   `json:"key"`
	Type    string   `json:"type"`
	Values  []string `json:"values,omitempty"`
	Default any      `json:"default,omitempty"`
	Label   string   `json:"label"`
	Help    string   `json:"help,omitempty"`
}

// Spec is a validated `server` block.
type Spec struct {
	MinAgentVersion string   `json:"minAgentVersion,omitempty"`
	Requires        []string `json:"requires,omitempty"`
	IsolatedJobs    bool     `json:"isolatedJobs,omitempty"`
	// Runtime is RuntimeJS (a classic script run by QuickJS) or RuntimeWasm
	// (a WASI preview 1 reactor module). It defaults to RuntimeJS.
	Runtime     string        `json:"runtime"`
	Entry       string        `json:"entry"`
	Provides    []API         `json:"provides"`
	Apps        []string      `json:"apps"`
	Permissions []Permission  `json:"permissions"`
	Config      []ConfigField `json:"config"`
	// HTTP is the public listener (server.http); nil without one.
	HTTP *HTTPSpec `json:"http,omitempty"`
	// Assets are zip archives served straight from disk.
	Assets []AssetSpec `json:"assets,omitempty"`
	// WebSocket lists the paths that upgrade to WebSockets on the
	// serverkit-authenticated listener (server.http.websocket covers the
	// public one): exact, or a prefix ending "/*".
	WebSocket []string `json:"websocket,omitempty"`
	// Tick is server.tick (nil without periodic onTick calls).
	Tick *TickSpec `json:"tick,omitempty"`
	// MemoryMB is server.memoryMB (0 = the 128 MB default).
	MemoryMB int `json:"memoryMB,omitempty"`
	// Service is server.service: one long-running Wasm instance handles
	// every call concurrently (service_manifest.go).
	Service bool `json:"service,omitempty"`
}

// Has reports whether the server declares permission.
func (s *Spec) Has(permission string) bool { return s.permission(permission) != nil }

func (s *Spec) permission(name string) *Permission {
	for i := range s.Permissions {
		if s.Permissions[i].Permission == name {
			return &s.Permissions[i]
		}
	}
	return nil
}

// BlobQuotaBytes is the server.blobs quota (0 without the permission).
func (s *Spec) BlobQuotaBytes() int64 {
	p := s.permission(PermBlobs)
	if p == nil {
		return 0
	}
	quota := p.QuotaMB
	if quota == 0 {
		quota = defaultBlobQuotaMB
	}
	return int64(quota) << 20
}

// AgentProviders lists server.agent providers (nil without the permission).
func (s *Spec) AgentProviders() []string {
	if p := s.permission(PermAgent); p != nil {
		return append([]string(nil), p.Providers...)
	}
	return nil
}

// NetPatterns returns the normalized server.net connect patterns.
func (s *Spec) NetPatterns() []string {
	p := s.permission(PermNet)
	if p == nil {
		return nil
	}
	patterns, _ := connect.Patterns(p.Connect, "https")
	return patterns
}

// Package is the identity of a server package plus its validated block.
type Package struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
	Icon    string `json:"icon,omitempty"`
	Server  *Spec  `json:"server"`
}

// ParsePackage validates a schema-v2 manifest that carries a `server`
// block (contract section 1).
func ParsePackage(manifest map[string]any) (*Package, error) {
	if manifest == nil {
		return nil, errors.New("manifest is missing")
	}
	block, ok := manifest["server"]
	if !ok || block == nil {
		return nil, errors.New("this package is not a server (no server block)")
	}
	spec, err := ParseSpec(block)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(stringOf(manifest["name"]))
	if name == "" {
		name = strings.TrimSpace(stringOf(manifest["id"]))
	}
	if name == "" {
		return nil, errors.New("manifest name is required")
	}
	if utf8.RuneCountInString(name) > 80 {
		name = string([]rune(name)[:80])
	}
	version := strings.TrimSpace(stringOf(manifest["version"]))
	if utf8.RuneCountInString(version) > 40 {
		return nil, errors.New("manifest version is longer than 40 characters")
	}
	return &Package{ID: stringOf(manifest["id"]), Name: name, Version: version, Icon: stringOf(manifest["icon"]), Server: spec}, nil
}

// ParseSpec validates a `server` block given as decoded JSON (map) or raw
// JSON bytes.
func ParseSpec(block any) (*Spec, error) {
	var raw map[string]any
	switch value := block.(type) {
	case map[string]any:
		raw = value
	case json.RawMessage:
		if err := json.Unmarshal(value, &raw); err != nil {
			return nil, errors.New("server block must be an object")
		}
	case []byte:
		if err := json.Unmarshal(value, &raw); err != nil {
			return nil, errors.New("server block must be an object")
		}
	default:
		return nil, errors.New("server block must be an object")
	}
	if raw == nil {
		return nil, errors.New("server block must be an object")
	}
	spec := &Spec{Apps: []string{}, Permissions: []Permission{}, Config: []ConfigField{}}
	runtime := RuntimeJS
	if value, present := raw["runtime"]; present && value != nil {
		runtime = stringOf(value)
		if runtime != RuntimeJS && runtime != RuntimeWasm {
			return nil, errors.New(`server.runtime must be "js" or "wasm"`)
		}
	}
	spec.Runtime = runtime
	entry, err := validEntry(stringOf(raw["entry"]), runtime)
	if err != nil {
		return nil, err
	}
	spec.Entry = entry

	provides, _ := raw["provides"].([]any)
	if len(provides) < 1 || len(provides) > 8 {
		return nil, errors.New("server.provides must list 1 to 8 APIs")
	}
	seenAPI := map[string]bool{}
	for _, item := range provides {
		object, _ := item.(map[string]any)
		api := strings.TrimSpace(stringOf(object["api"]))
		v, ok := wholeNumber(object["v"])
		if !apiIDPattern.MatchString(api) || !ok || v < 1 || v > 1_000_000 {
			return nil, fmt.Errorf("server.provides has an invalid API %q", api)
		}
		if seenAPI[api] {
			return nil, fmt.Errorf("server.provides lists %s twice", api)
		}
		seenAPI[api] = true
		spec.Provides = append(spec.Provides, API{API: api, V: int(v)})
	}

	if value, present := raw["apps"]; present && value != nil {
		apps, ok := value.([]any)
		if !ok || len(apps) > 8 {
			return nil, errors.New("server.apps must list at most 8 store ids")
		}
		for _, item := range apps {
			app, _ := item.(string)
			if !apiIDPattern.MatchString(app) {
				return nil, fmt.Errorf("server.apps has an invalid store id %q", app)
			}
			spec.Apps = append(spec.Apps, app)
		}
	}

	if value, present := raw["permissions"]; present && value != nil {
		list, ok := value.([]any)
		if !ok {
			return nil, errors.New("server.permissions must be a list")
		}
		seen := map[string]bool{}
		for _, item := range list {
			permission, err := parsePermission(item)
			if err != nil {
				return nil, err
			}
			if seen[permission.Permission] {
				return nil, fmt.Errorf("server.permissions declares %s twice", permission.Permission)
			}
			seen[permission.Permission] = true
			spec.Permissions = append(spec.Permissions, permission)
		}
	}

	if value, present := raw["config"]; present && value != nil {
		list, ok := value.([]any)
		if !ok || len(list) > maxConfigFields {
			return nil, fmt.Errorf("server.config must list at most %d fields", maxConfigFields)
		}
		seen := map[string]bool{}
		for _, item := range list {
			field, err := parseConfigField(item)
			if err != nil {
				return nil, err
			}
			if seen[field.Key] {
				return nil, fmt.Errorf("server.config declares %s twice", field.Key)
			}
			seen[field.Key] = true
			spec.Config = append(spec.Config, field)
		}
	}
	if err := spec.validateNetConfigKeys(); err != nil {
		return nil, err
	}
	if spec.Has(PermSubmit) && !spec.Has(PermAgent) {
		return nil, errors.New("server.agent.submit requires server.agent")
	}
	if err := spec.parsePublic(raw); err != nil {
		return nil, err
	}
	if err := spec.parseRealtime(raw); err != nil {
		return nil, err
	}
	if err := spec.requirements(raw); err != nil {
		return nil, err
	}
	if err := spec.parseService(raw); err != nil {
		return nil, err
	}
	return spec, nil
}

// validEntry checks server.entry for runtime: a relative path to a .js file
// (js) or a .wasm file (wasm).
func validEntry(entry, runtime string) (string, error) {
	extension := ".js"
	if runtime == RuntimeWasm {
		extension = ".wasm"
	}
	invalid := fmt.Errorf("server.entry must be a relative path to a %s file", extension)
	if entry == "" || len(entry) > 200 || strings.HasPrefix(entry, "/") || strings.Contains(entry, "\\") || !strings.HasSuffix(entry, extension) {
		return "", invalid
	}
	for _, part := range strings.Split(entry, "/") {
		if part == "" || part == "." || part == ".." || !entrySegment.MatchString(part) {
			return "", invalid
		}
	}
	return path.Clean(entry), nil
}

func parsePermission(item any) (Permission, error) {
	object, ok := item.(map[string]any)
	if !ok {
		return Permission{}, errors.New("server.permissions entries must be objects")
	}
	p := Permission{Permission: strings.TrimSpace(stringOf(object["permission"])), Reason: strings.TrimSpace(stringOf(object["reason"]))}
	switch p.Permission {
	case PermStore, PermBlobs, PermSecrets, PermAgent, PermNet, PermJobs, PermSubmit, PermHTTP, PermFiles, PermMedia, PermDisk:
	default:
		return Permission{}, fmt.Errorf("server.permissions has an unknown permission %q", p.Permission)
	}
	if utf8.RuneCountInString(p.Reason) < minReasonLength {
		return Permission{}, fmt.Errorf("%s needs a reason of at least %d characters", p.Permission, minReasonLength)
	}
	if utf8.RuneCountInString(p.Reason) > 400 {
		return Permission{}, fmt.Errorf("%s reason is longer than 400 characters", p.Permission)
	}
	if value, present := object["quotaMB"]; present && value != nil {
		quota, ok := wholeNumber(value)
		if p.Permission != PermBlobs && p.Permission != PermDisk || !ok || quota < 1 || quota > 65536 {
			return Permission{}, errors.New("quotaMB is allowed only on server.blobs and server.disk and must be 1 to 65536")
		}
		p.QuotaMB = int(quota)
	}
	if (p.Permission == PermBlobs || p.Permission == PermDisk) && p.QuotaMB == 0 {
		p.QuotaMB = defaultBlobQuotaMB
	}
	if value, present := object["providers"]; present && value != nil || p.Permission == PermAgent {
		if p.Permission != PermAgent {
			return Permission{}, errors.New("providers is allowed only on server.agent")
		}
		list, _ := value.([]any)
		if len(list) == 0 {
			return Permission{}, errors.New("server.agent must list providers (claude, codex)")
		}
		seen := map[string]bool{}
		for _, entry := range list {
			provider, _ := entry.(string)
			if provider != "claude" && provider != "codex" {
				return Permission{}, fmt.Errorf("server.agent has an unknown provider %q", provider)
			}
			if !seen[provider] {
				seen[provider] = true
				p.Providers = append(p.Providers, provider)
			}
		}
	}
	if err := parseNetPermission(object, &p); err != nil {
		return Permission{}, err
	}
	if value, present := object["configKey"]; present && value != nil || p.Permission == PermFiles {
		key, _ := value.(string)
		if p.Permission != PermFiles {
			return Permission{}, errors.New("configKey is allowed only on server.files")
		}
		if !configKeyPattern.MatchString(key) {
			return Permission{}, errors.New("server.files must name its paths config entry in configKey")
		}
		p.ConfigKey = key
	}
	if value, present := object["watch"]; present && value != nil {
		if p.Watch, ok = value.(bool); !ok || p.Permission != PermFiles {
			return Permission{}, errors.New("watch is allowed only on server.files and must be true or false")
		}
	}
	if value, present := object["write"]; present && value != nil {
		if p.Write, ok = value.(bool); !ok || p.Permission != PermFiles {
			return Permission{}, errors.New("write is allowed only on server.files and must be true or false")
		}
	}
	if value, present := object["transcode"]; present && value != nil {
		flag, ok := value.(bool)
		if p.Permission != PermMedia || !ok {
			return Permission{}, errors.New("transcode is allowed only on server.media and must be true or false")
		}
		p.Transcode = flag
	}
	if err := p.parseDatabases(object); err != nil {
		return Permission{}, err
	}
	return p, nil
}

func parseConfigField(item any) (ConfigField, error) {
	object, ok := item.(map[string]any)
	if !ok {
		return ConfigField{}, errors.New("server.config entries must be objects")
	}
	field := ConfigField{
		Key:   stringOf(object["key"]),
		Type:  stringOf(object["type"]),
		Label: strings.TrimSpace(stringOf(object["label"])),
		Help:  strings.TrimSpace(stringOf(object["help"])),
	}
	if !configKeyPattern.MatchString(field.Key) {
		return ConfigField{}, fmt.Errorf("server.config key %q is invalid", field.Key)
	}
	if field.Label == "" || utf8.RuneCountInString(field.Label) > 80 {
		return ConfigField{}, fmt.Errorf("server.config %s needs a label of 1 to 80 characters", field.Key)
	}
	if utf8.RuneCountInString(field.Help) > 400 {
		return ConfigField{}, fmt.Errorf("server.config %s help is longer than 400 characters", field.Key)
	}
	switch field.Type {
	case "string", "number", "boolean", "secret", "paths":
		if value, present := object["values"]; present && value != nil {
			return ConfigField{}, fmt.Errorf("server.config %s: values is allowed only on enum fields", field.Key)
		}
	case "enum":
		list, _ := object["values"].([]any)
		if len(list) == 0 || len(list) > 64 {
			return ConfigField{}, fmt.Errorf("server.config %s must list 1 to 64 values", field.Key)
		}
		seen := map[string]bool{}
		for _, entry := range list {
			value, ok := entry.(string)
			if !ok || value == "" || len(value) > 100 || seen[value] {
				return ConfigField{}, fmt.Errorf("server.config %s has an invalid value", field.Key)
			}
			seen[value] = true
			field.Values = append(field.Values, value)
		}
	default:
		return ConfigField{}, fmt.Errorf("server.config %s has an unknown type %q", field.Key, field.Type)
	}
	if value, present := object["default"]; present && value != nil {
		normalized, err := field.normalize(value)
		if err != nil {
			return ConfigField{}, fmt.Errorf("server.config %s default: %v", field.Key, err)
		}
		field.Default = normalized
	}
	if !field.ownerOnly() {
		return field, nil
	}
	// Grants that only the machine owner may make: folder access and the
	// media tool binary. A package may declare these keys but never
	// pre-fill them.
	if field.Key == FFmpegPathConfigKey && field.Type != "string" {
		return ConfigField{}, fmt.Errorf("server.config %s must be a string", field.Key)
	}
	switch value := field.Default.(type) {
	case nil:
	case string:
		if value != "" {
			return ConfigField{}, fmt.Errorf("server.config %s may not have a default; the machine owner sets it", field.Key)
		}
	case []string:
		if len(value) > 0 {
			return ConfigField{}, fmt.Errorf("server.config %s may not have a default; the machine owner chooses the folders", field.Key)
		}
	}
	field.Default = nil
	return field, nil
}

const maxConfigValueLength = 4096

// normalize checks value against the field type and returns its canonical
// form (string, float64 or bool).
func (field ConfigField) normalize(value any) (any, error) {
	switch field.Type {
	case "string", "secret":
		text, ok := value.(string)
		if !ok {
			return nil, errors.New("must be a string")
		}
		if len(text) > maxConfigValueLength {
			return nil, fmt.Errorf("must be at most %d bytes", maxConfigValueLength)
		}
		return text, nil
	case "number":
		var number float64
		switch typed := value.(type) {
		case float64:
			number = typed
		case int:
			number = float64(typed)
		case int64:
			number = float64(typed)
		case json.Number:
			parsed, err := typed.Float64()
			if err != nil {
				return nil, errors.New("must be a number")
			}
			number = parsed
		default:
			return nil, errors.New("must be a number")
		}
		if math.IsNaN(number) || math.IsInf(number, 0) {
			return nil, errors.New("must be a finite number")
		}
		return number, nil
	case "boolean":
		flag, ok := value.(bool)
		if !ok {
			return nil, errors.New("must be true or false")
		}
		return flag, nil
	case "enum":
		text, ok := value.(string)
		if !ok {
			return nil, errors.New("must be one of the listed values")
		}
		for _, allowed := range field.Values {
			if allowed == text {
				return text, nil
			}
		}
		return nil, errors.New("must be one of the listed values")
	case "paths":
		return normalizePaths(value)
	}
	return nil, errors.New("unknown type")
}

func stringOf(value any) string {
	text, _ := value.(string)
	return text
}

func wholeNumber(value any) (int64, bool) {
	switch typed := value.(type) {
	case float64:
		if typed != math.Trunc(typed) || math.Abs(typed) > 1<<53 {
			return 0, false
		}
		return int64(typed), true
	case int:
		return int64(typed), true
	case int64:
		return typed, true
	case json.Number:
		parsed, err := typed.Int64()
		return parsed, err == nil
	}
	return 0, false
}

// covers conservatively requires manual review for new grants, destinations,
// providers or storage increases. Removing access may update automatically.
func (s *Spec) covers(next *Spec) bool {
	for _, p := range next.Permissions {
		old := s.permission(p.Permission)
		if old == nil || p.QuotaMB > old.QuotaMB {
			return false
		}
		for _, v := range p.Providers {
			if !slices.Contains(old.Providers, v) {
				return false
			}
		}
		for _, v := range p.Connect {
			if !slices.Contains(old.Connect, v) {
				return false
			}
		}
		if !coversNetConfigKeys(old, &p) {
			return false
		}
		if p.Transcode && !old.Transcode || p.Watch && !old.Watch || p.Write && !old.Write || p.ConfigKey != old.ConfigKey {
			return false
		}
		for _, v := range p.Databases {
			if !slices.Contains(old.Databases, v) {
				return false
			}
		}
	}
	return s.coversPublic(next) && s.coversRealtime(next) && s.coversService(next)
}
