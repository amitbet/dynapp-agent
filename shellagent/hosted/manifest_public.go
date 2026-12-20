package hosted

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

// Public HTTP, static assets and media folders (contract section 4c).

const (
	maxWebSocketPaths = 8
	maxAssets         = 4
	maxAssetBytes     = 256 << 20
	maxConfigPaths    = 32
	maxConfigPathLen  = 1024
)

var (
	webSocketPathPattern = regexp.MustCompile(`^(/[A-Za-z0-9._~-]+)+(/\*)?$|^/\*$`)
	windowsAbsPath       = regexp.MustCompile(`^[A-Za-z]:[\\/]`)
)

// HTTPSpec is server.http: a public listener whose clients the server
// authenticates itself.
type HTTPSpec struct {
	// Port is the preferred port (0 = use the stable fallback port).
	Port int `json:"port,omitempty"`
	// WebSocket lists the paths that upgrade to WebSockets: exact, or a
	// prefix ending "/*".
	WebSocket []string `json:"websocket,omitempty"`
	// LAN also binds every LAN address the agent serves.
	LAN bool `json:"lan,omitempty"`
	// LANConfigKey, with LAN, names a boolean config entry the owner
	// turns on to allow LAN access (capability http.lanConfig); LAN
	// sockets are bound only while it is true. Without it, LAN alone
	// decides.
	LANConfigKey string `json:"lanConfigKey,omitempty"`
}

// CapHTTPLANConfig is the server.requires token for server.http
// lanConfigKey.
const CapHTTPLANConfig = "http.lanConfig"

// PublicLAN reports whether the public listener binds LAN addresses for
// the effective config: the manifest allows it (lan) and, when it names
// a lanConfigKey, the owner turned that entry on.
func (s *Spec) PublicLAN(config map[string]any) bool {
	if s.HTTP == nil || !s.HTTP.LAN {
		return false
	}
	if s.HTTP.LANConfigKey == "" {
		return true
	}
	on, _ := config[s.HTTP.LANConfigKey].(bool)
	return on
}

// AssetSpec is one server.assets archive.
type AssetSpec struct {
	Archive string `json:"archive"`
	Mount   string `json:"mount"`
	Index   string `json:"index,omitempty"`
	SPA     bool   `json:"spa,omitempty"`
}

// FilesConfigKey is the `paths` config entry server.files reads its roots
// from ("" without the permission).
func (s *Spec) FilesConfigKey() string {
	if p := s.permission(PermFiles); p != nil {
		return p.ConfigKey
	}
	return ""
}

// MediaTranscode reports whether server.media allows transcode responses.
func (s *Spec) MediaTranscode() bool {
	p := s.permission(PermMedia)
	return p != nil && p.Transcode
}

// asset returns the server.assets entry for archive.
func (s *Spec) asset(archive string) *AssetSpec {
	for i := range s.Assets {
		if s.Assets[i].Archive == archive {
			return &s.Assets[i]
		}
	}
	return nil
}

// webSocketPath reports whether p upgrades to a WebSocket on the public
// listener (server.http.websocket) or, with public false, on the
// serverkit-authenticated one (server.websocket).
func (s *Spec) webSocketPath(p string, public bool) bool {
	patterns := s.WebSocket
	if public {
		if s.HTTP == nil {
			return false
		}
		patterns = s.HTTP.WebSocket
	}
	for _, pattern := range patterns {
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			if strings.HasPrefix(p, prefix) {
				return true
			}
		} else if p == pattern {
			return true
		}
	}
	return false
}

// hasWebSockets reports whether any listener accepts WebSockets.
func (s *Spec) hasWebSockets() bool {
	return len(s.WebSocket) > 0 || s.HTTP != nil && len(s.HTTP.WebSocket) > 0
}

// parseWebSocketPaths validates a websocket path list named field.
func parseWebSocketPaths(list any, field string, authenticated bool) ([]string, error) {
	items, ok := list.([]any)
	if !ok || len(items) > maxWebSocketPaths {
		return nil, fmt.Errorf("%s must list at most %d paths", field, maxWebSocketPaths)
	}
	var paths []string
	for _, item := range items {
		p, _ := item.(string)
		if len(p) > 200 || !webSocketPathPattern.MatchString(p) || strings.Contains(p, "/../") || strings.Contains(p, "/./") ||
			strings.HasSuffix(p, "/..") || strings.HasSuffix(p, "/.") || reservedPublicPath(p) || authenticated && reservedAuthenticatedPath(p) || slices.Contains(paths, p) {
			return nil, fmt.Errorf("%s has an invalid path %q", field, p)
		}
		paths = append(paths, p)
	}
	return paths, nil
}

func (s *Spec) parsePublic(raw map[string]any) error {
	if value, present := raw["http"]; present && value != nil {
		object, ok := value.(map[string]any)
		if !ok {
			return errors.New("server.http must be an object")
		}
		spec := &HTTPSpec{}
		if port, present := object["port"]; present && port != nil {
			n, ok := wholeNumber(port)
			if !ok || n < 1024 || n > 65535 {
				return errors.New("server.http.port must be 1024 to 65535")
			}
			spec.Port = int(n)
		}
		if list, present := object["websocket"]; present && list != nil {
			paths, err := parseWebSocketPaths(list, "server.http.websocket", false)
			if err != nil {
				return err
			}
			spec.WebSocket = paths
		}
		if lan, present := object["lan"]; present && lan != nil {
			flag, ok := lan.(bool)
			if !ok {
				return errors.New("server.http.lan must be true or false")
			}
			spec.LAN = flag
		}
		if value, present := object["lanConfigKey"]; present && value != nil {
			key, ok := value.(string)
			if !ok || key == "" {
				return errors.New("server.http.lanConfigKey must name a config entry")
			}
			if !spec.LAN {
				return errors.New(`server.http.lanConfigKey requires "lan": true`)
			}
			found := false
			for _, field := range s.Config {
				if field.Key != key {
					continue
				}
				found = true
				if field.Type != "boolean" {
					return fmt.Errorf("server.http.lanConfigKey %s must name a boolean config entry", key)
				}
				if field.Default != nil && field.Default != false {
					return fmt.Errorf("server.http.lanConfigKey %s may only default to false: the owner turns LAN access on", key)
				}
			}
			if !found {
				return fmt.Errorf("server.http.lanConfigKey %s is not in server.config", key)
			}
			spec.LANConfigKey = key
		}
		s.HTTP = spec
	}
	if list, present := raw["websocket"]; present && list != nil {
		paths, err := parseWebSocketPaths(list, "server.websocket", true)
		if err != nil {
			return err
		}
		s.WebSocket = paths
	}
	if (s.HTTP != nil) != s.Has(PermHTTP) {
		return errors.New("server.http and the server.http permission must be declared together")
	}
	if value, present := raw["assets"]; present && value != nil {
		items, ok := value.([]any)
		if !ok || len(items) > maxAssets {
			return fmt.Errorf("server.assets must list at most %d archives", maxAssets)
		}
		for _, item := range items {
			asset, err := parseAsset(item, s.Entry)
			if err != nil {
				return err
			}
			for _, other := range s.Assets {
				if other.Archive == asset.Archive || other.Mount == asset.Mount {
					return fmt.Errorf("server.assets lists %s twice", asset.Archive)
				}
			}
			s.Assets = append(s.Assets, asset)
		}
	}
	if key := s.FilesConfigKey(); key != "" {
		found := false
		for _, field := range s.Config {
			if field.Key == key {
				if field.Type != "paths" {
					return fmt.Errorf("server.files configKey %s must name a paths config entry", key)
				}
				found = true
			}
		}
		if !found {
			return fmt.Errorf("server.files configKey %s is not in server.config", key)
		}
	}
	if s.Has(PermMedia) && !s.Has(PermFiles) {
		return errors.New("server.media requires server.files")
	}
	if s.Has(PermDisk) && s.Runtime != RuntimeWasm {
		return errors.New(`server.disk requires "runtime": "wasm"`)
	}
	return nil
}

func parseAsset(item any, entry string) (AssetSpec, error) {
	object, ok := item.(map[string]any)
	if !ok {
		return AssetSpec{}, errors.New("server.assets entries must be objects")
	}
	asset := AssetSpec{Archive: stringOf(object["archive"]), Mount: stringOf(object["mount"]), Index: stringOf(object["index"])}
	if _, err := validEntryPath(asset.Archive); err != nil || len(asset.Archive) > 200 || !strings.HasSuffix(asset.Archive, ".zip") || asset.Archive == entry {
		return AssetSpec{}, fmt.Errorf("server.assets archive %q must be a relative path to a .zip file", asset.Archive)
	}
	mount := asset.Mount
	validMount := strings.HasPrefix(mount, "/") && strings.HasSuffix(mount, "/") && len(mount) <= 200
	if validMount && mount != "/" {
		_, err := validEntryPath(strings.Trim(mount, "/"))
		validMount = err == nil && !reservedPublicPath(mount)
	}
	if !validMount {
		return AssetSpec{}, fmt.Errorf("server.assets mount %q must be a path that starts and ends with /", mount)
	}
	if asset.Index == "" {
		asset.Index = "index.html"
	}
	if _, err := validEntryPath(asset.Index); err != nil || len(asset.Index) > 200 {
		return AssetSpec{}, fmt.Errorf("server.assets index %q is invalid", asset.Index)
	}
	if value, present := object["spa"]; present && value != nil {
		flag, ok := value.(bool)
		if !ok {
			return AssetSpec{}, errors.New("server.assets spa must be true or false")
		}
		asset.SPA = flag
	}
	return asset, nil
}

// reservedAuthenticatedPath reports paths the serverkit listener routes
// before the guest (the assistant, when the server declares one).
func reservedAuthenticatedPath(p string) bool {
	return p == "/v1/assistant" || strings.HasPrefix(p, "/v1/assistant/")
}

// reservedPublicPath reports paths the host always answers itself.
func reservedPublicPath(p string) bool {
	return p == "/health" || strings.HasPrefix(p, "/health/") || strings.HasPrefix(p, "/.well-known/") || strings.HasPrefix(p, "/_mcp/") || p == "/_mcp"
}

// normalizePaths validates a `paths` config value: up to 32 absolute,
// clean directory paths, without duplicates.
func normalizePaths(value any) (any, error) {
	var items []string
	switch typed := value.(type) {
	case []string:
		items = typed
	case []any:
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, errors.New("must be a list of folder paths")
			}
			items = append(items, text)
		}
	default:
		return nil, errors.New("must be a list of folder paths")
	}
	if len(items) > maxConfigPaths {
		return nil, fmt.Errorf("must list at most %d folders", maxConfigPaths)
	}
	result := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" || len(item) > maxConfigPathLen || strings.ContainsRune(item, 0) {
			return nil, errors.New("has an invalid folder path")
		}
		switch {
		case windowsAbsPath.MatchString(item):
			rest := path.Clean("/" + strings.ReplaceAll(item[3:], "\\", "/"))
			item = strings.ToUpper(item[:1]) + ":\\" + strings.ReplaceAll(strings.TrimPrefix(rest, "/"), "/", "\\")
		case strings.HasPrefix(item, "/"):
			item = path.Clean(item)
		default:
			return nil, fmt.Errorf("folder %q must be an absolute path", item)
		}
		if !slices.Contains(result, item) {
			result = append(result, item)
		}
	}
	return result, nil
}

// coversPublic requires manual review when an update adds assets, a public
// listener, LAN exposure or WebSocket paths.
func (s *Spec) coversPublic(next *Spec) bool {
	for _, asset := range next.Assets {
		if s.asset(asset.Archive) == nil {
			return false
		}
	}
	if next.HTTP == nil {
		return true
	}
	if s.HTTP == nil || next.HTTP.LAN && !s.HTTP.LAN {
		return false
	}
	// Dropping the owner's switch exposes the listener on the LAN without
	// it. (Adding one, or renaming it, only narrows exposure: the new
	// entry starts off.)
	if next.HTTP.LAN && next.HTTP.LANConfigKey == "" && s.HTTP.LANConfigKey != "" {
		return false
	}
	for _, p := range next.HTTP.WebSocket {
		if !slices.Contains(s.HTTP.WebSocket, p) {
			return false
		}
	}
	return true
}
