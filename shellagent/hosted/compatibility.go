package hosted

import (
	"github.com/amitbet/dynapp-agent/shellagent/imaging"

	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var releasePattern = regexp.MustCompile("^(0|[1-9][0-9]{0,8})[.](0|[1-9][0-9]{0,8})[.](0|[1-9][0-9]{0,8})$")
var featurePattern = regexp.MustCompile("^[a-z][a-zA-Z0-9.-]{0,79}$")

func (s *Spec) requirements(raw map[string]any) error {
	if v, ok := raw["minAgentVersion"]; ok {
		s.MinAgentVersion, _ = v.(string)
		if !releasePattern.MatchString(s.MinAgentVersion) {
			return fmt.Errorf("server.minAgentVersion must be major.minor.patch")
		}
	}
	if v, ok := raw["requires"]; ok {
		list, ok := v.([]any)
		if !ok || len(list) > 64 {
			return fmt.Errorf("server.requires must list at most 64 capabilities")
		}
		for _, item := range list {
			name, _ := item.(string)
			if !featurePattern.MatchString(name) || slices.Contains(s.Requires, name) {
				return fmt.Errorf("invalid or repeated server.requires entry %q", name)
			}
			s.Requires = append(s.Requires, name)
		}
	}
	if v, ok := raw["isolatedJobs"]; ok {
		flag, ok := v.(bool)
		if !ok || flag && !s.Has(PermJobs) {
			return fmt.Errorf("server.isolatedJobs must be boolean and requires server.jobs when enabled")
		}
		s.IsolatedJobs = flag
	}
	return nil
}

// Capability names a package may list in server.requires (section 4c).
const (
	CapHTTPPublic     = "http.public"
	CapFSRead         = "fs.read"
	CapMediaTools     = "media.tools"
	CapMediaTranscode = "media.transcode"
	// CapMediaScenes adds media.sceneChanges and maxHeight on
	// media.extractImage.
	CapMediaScenes = "media.scenes"
	// CapMediaConvert adds media.convert: ffmpeg output to a file on the
	// server's private disk (server.disk).
	CapMediaConvert = "media.convert"
	// CapImageCrop adds crop and fill to image.resize.
	CapImageCrop  = "image.crop"
	CapBodyStream = "body.stream"
	CapWebSocket  = "ws"
	// Real-time servers: periodic onTick calls and binary WebSocket frames
	// (with ws.sendMany).
	CapServerTick = "server.tick"
	CapWSBinary   = "ws.binary"
	// CapWasmService: server.service, a long-running Wasm instance.
	CapWasmService = "wasm.service"
	// CapNative: the native_* imports of Wasm servers (native_ops.go).
	CapNative = "native.v1"
	// CapCallData: bytes instead of base64 in host_call for Wasm servers,
	// in replies ("raw": true) and in blobs.put's arguments.
	CapCallData = "calls.data"
)

type RuntimeInfo struct {
	AgentVersion string   `json:"agentVersion"`
	Capabilities []string `json:"capabilities"`
	// MediaTools reports whether ffmpeg and ffprobe were found. media.*
	// ops fail with code Unavailable without them.
	MediaTools bool `json:"mediaTools"`
	// ImageDecoder is "turbojpeg" when libturbojpeg ships beside the agent
	// (fast JPEG image.resize), else "go".
	ImageDecoder string `json:"imageDecoder"`
}

// Runtime support is distinct from permissions granted to an individual install.
func (m *Manager) RuntimeInfo() RuntimeInfo {
	names := []string{"runtime.js", "runtime.wasm", "jobs.isolated", "snapshots.v1", CapSnapshotsV2, CapSettings, "blobs.read", "blobs.zip", "net.download", PermStore, PermNet, PermJobs, PermBlobs,
		// Section 4c: public HTTP, assets, media folders and host-streamed bodies.
		CapHTTPPublic, CapHTTPLANConfig, CapFSRead, CapMediaTools, CapMediaTranscode, CapMediaScenes, CapMediaConvert, CapImageCrop, CapBodyStream, CapWebSocket, CapServerTick, CapWSBinary, CapWasmService, CapNative, CapCallData, CapNetOwnerOrigins, CapNetOriginList, CapNetRedirects, CapEntryGzip, "config.paths", "server.assets", "image.resize", PermHTTP, PermFiles, PermMedia,
		// Database v2: named databases, handles, typed values and cursors.
		CapDatabaseV2, CapDatabaseFunctions}
	names = append(names, fsCapabilities()...)
	if m.assistantFactory() != nil {
		names = append(names, PermAgent, PermSubmit, "assistant.skills", "assistant.prepare", "assistant.complete", "assistant.structuredCompletion", "assistant.customRoutes", "assistant.deleteSession", "assistant.images", "assistant.turnText")
	}
	if m.scanner() != nil {
		names = append(names, PermSecrets)
	}
	slices.Sort(names)
	return RuntimeInfo{AgentVersion: m.opts.AgentVersion, Capabilities: names, MediaTools: mediaToolsFound(), ImageDecoder: imaging.Native()}
}
func versionParts(v string) []int {
	var result []int
	for _, part := range strings.Split(v, ".") {
		n, _ := strconv.Atoi(part)
		result = append(result, n)
	}
	return result
}
func (m *Manager) compatible(s *Spec) error {
	info := m.RuntimeInfo()
	if min := s.MinAgentVersion; min != "" {
		v := strings.TrimPrefix(info.AgentVersion, "v")
		if !releasePattern.MatchString(v) || slices.Compare(versionParts(v), versionParts(min)) < 0 {
			return fmt.Errorf("requires DynApp Agent %s or newer (installed %q)", min, info.AgentVersion)
		}
	}
	for _, name := range s.Requires {
		if !slices.Contains(info.Capabilities, name) {
			return fmt.Errorf("agent does not support required server capability %q", name)
		}
	}
	return nil
}
