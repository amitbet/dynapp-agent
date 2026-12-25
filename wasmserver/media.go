package wasmserver

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
)

// Host-streamed responses, public HTTP, WebSockets, read-only media folders
// and media tools. See docs/hosted-servers.md section 4c in the DynApp repo.

// FileBody streams a file under one of the server's media roots
// (server.files). The host answers Range, If-Modified-Since and HEAD.
type FileBody struct {
	// Path is a host path under a server.files root.
	Path string `json:"path,omitempty"`
	// GuestPath is a path in the module's file system under a mounted
	// folder (/data/... for server.disk, or a root's GuestPath); the host
	// maps it back through the mount's confinement. When both are set,
	// GuestPath wins and Path is ignored. Needs agent capability disk.v1.
	GuestPath   string `json:"guestPath,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	// Download, when set, sends Content-Disposition: attachment with this name.
	Download string `json:"download,omitempty"`
	// Size and ModTimeUnixNano, when set, describe the file the server
	// checked (from Stat on its open file). The host then serves the file
	// only if the one it opens has the same size and modification time,
	// and otherwise answers 503 with Retry-After, so a file replaced in
	// between is never served in place of the one checked. Older agents
	// ignore them. ServeGuestFileChecked fills them.
	Size            *int64 `json:"size,omitempty"`
	ModTimeUnixNano int64  `json:"modTimeUnixNano,omitempty"`
}

// BlobBody streams a server.blobs object with Range support.
type BlobBody struct {
	Key         string `json:"key"`
	ContentType string `json:"contentType,omitempty"`
}

// AssetBody streams a file from the package's server.assets archives, for
// example {Archive: "web.zip", Path: "index.html"}.
type AssetBody struct {
	Archive string `json:"archive"`
	Path    string `json:"path"`
}

// TranscodeBody asks the host to process media (server.media with
// "transcode": true) on a file under a media root and stream the result.
// Output "progressive" streams one file; "hls" serves one segment of a
// host-managed HLS job keyed by JobID. "hls-remux" serves a native fMP4
// fragment using the keyframe durations returned by media.remuxPlan.
// "hls-audio" uses that planner to copy video and convert audio to AAC.
// Both planner modes require distinct absolute VideoStream and AudioStream
// indexes, identical on the plan, initialization and segment requests.
// Matroska supports AVC and HEVC Main/Main 10 with AAC-LC for native copy.
// Check client support and select ordinary HLS when planning fails.
type TranscodeBody struct {
	JobID         string  `json:"jobId"`
	Path          string  `json:"path"`
	Output        string  `json:"output"`    // "progressive" | "hls" | "hls-remux" | "hls-audio"
	Container     string  `json:"container"` // mp4, mkv, webm, ts, mp3, aac, flac, ogg, opus
	StartSeconds  float64 `json:"startSeconds,omitempty"`
	VideoCodec    string  `json:"videoCodec,omitempty"` // copy, h264, hevc, vp9, av1; empty = no video
	AudioCodec    string  `json:"audioCodec,omitempty"` // copy, aac, mp3, opus, flac, ac3; empty = no audio
	VideoBitrate  int64   `json:"videoBitrate,omitempty"`
	AudioBitrate  int64   `json:"audioBitrate,omitempty"`
	AudioChannels int     `json:"audioChannels,omitempty"`
	MaxWidth      int     `json:"maxWidth,omitempty"`
	MaxHeight     int     `json:"maxHeight,omitempty"`
	MaxFramerate  float64 `json:"maxFramerate,omitempty"`
	VideoStream   *int    `json:"videoStream,omitempty"` // absolute ffprobe stream index
	AudioStream   *int    `json:"audioStream,omitempty"`
	// BurnSubtitle burns this subtitle stream index into the video.
	BurnSubtitle *int `json:"burnSubtitle,omitempty"`
	// HLS only.
	SegmentSeconds float64 `json:"segmentSeconds,omitempty"`
	SegmentIndex   int     `json:"segmentIndex,omitempty"`
	SegmentFormat  string  `json:"segmentFormat,omitempty"` // ts | mp4 (fMP4); "init" segment is SegmentIndex -1 for mp4
}

// WSEvent is one WebSocket event: "open" (Req and Ctx are set; reply
// Accept to keep the connection), "message" (Text, or Binary for a binary
// frame) or "close".
type WSEvent struct {
	Event  string   `json:"event"`
	ConnID string   `json:"connId"`
	Req    *Request `json:"req,omitempty"`
	Text   string   `json:"text,omitempty"`
	// Binary is a binary frame's payload (nil for text frames).
	Binary []byte `json:"binary,omitempty"`
	// Ctx accompanies "open": User is set when the client sent a DynApp
	// token, and Public is true.
	Ctx *Context `json:"ctx,omitempty"`
}

// WSReply answers a WSEvent. Send (text frames), then SendBinary (binary
// frames), are delivered to that connection.
type WSReply struct {
	Accept     bool     `json:"accept,omitempty"`
	Send       []string `json:"send,omitempty"`
	SendBinary [][]byte `json:"sendBinary,omitempty"`
}

type wsAPI struct{}

// WS sends to open WebSocket connections from any call (request, job or ws).
var WS wsAPI

// Send writes one text frame to a connection.
func (wsAPI) Send(connID, text string) error {
	return Call("ws.send", map[string]any{"connId": connID, "text": text}, nil)
}

// SendBinary writes one binary frame to a connection.
func (wsAPI) SendBinary(connID string, data []byte) error {
	return Call("ws.send", map[string]any{"connId": connID, "bytes": data}, nil)
}

// SendMany writes one text frame to each connection and returns the ids
// that could not take it (closed, unknown or over their send budget).
func (wsAPI) SendMany(connIDs []string, text string) (failed []string, err error) {
	err = Call("ws.sendMany", map[string]any{"connIds": connIDs, "text": text}, &failed)
	return failed, err
}

// SendManyBinary is SendMany with one binary frame.
func (wsAPI) SendManyBinary(connIDs []string, data []byte) (failed []string, err error) {
	err = Call("ws.sendMany", map[string]any{"connIds": connIDs, "bytes": data}, &failed)
	return failed, err
}

// Close closes a connection.
func (wsAPI) Close(connID string, code int) error {
	return Call("ws.close", map[string]any{"connId": connID, "code": code}, nil)
}

// List returns the open connection ids.
func (wsAPI) List() ([]string, error) {
	var ids []string
	err := Call("ws.list", map[string]any{}, &ids)
	return ids, err
}

// FileInfo describes a file or directory under a media root.
type FileInfo struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	MtimeMs int64  `json:"mtimeMs"`
	CtimeMs int64  `json:"ctimeMs"`
}

// Root is one owner-approved, read-only folder.
type Root struct {
	Path string `json:"path"`
	Name string `json:"name"`
	// GuestPath is where the root is mounted read-only in the module's
	// file system (agent capability fs.wasi), so os.Open, os.ReadDir and
	// filepath.WalkDir work on it. It equals Path on macOS and Linux; on
	// Windows C:\Photos mounts at /c/Photos. Empty on older agents.
	GuestPath string `json:"guestPath,omitempty"`
}

type fsAPI struct{}

// FS reads owner-approved media folders (server.files). Paths are absolute
// host paths; anything outside a root fails with code "PermissionDenied".
var FS fsAPI

// Roots lists the approved folders.
func (fsAPI) Roots() ([]Root, error) {
	var roots []Root
	err := Call("fs.roots", map[string]any{}, &roots)
	return roots, err
}

// List lists a directory.
func (fsAPI) List(path string) ([]FileInfo, error) {
	var out struct {
		Entries []FileInfo `json:"entries"`
	}
	err := Call("fs.list", map[string]any{"path": path}, &out)
	return out.Entries, err
}

// Stat returns nil when the path does not exist.
func (fsAPI) Stat(path string) (*FileInfo, error) {
	var info *FileInfo
	err := Call("fs.stat", map[string]any{"path": path}, &info)
	return info, err
}

// Read reads up to 1 MiB from offset and returns the data and file size.
func (fsAPI) Read(path string, offset int64, length int) ([]byte, int64, error) {
	args, err := json.Marshal(map[string]any{"path": path, "offset": offset, "length": length, "raw": true})
	if err != nil {
		return nil, 0, err
	}
	data, raw, err := CallBinary("fs.read", args)
	if err != nil {
		return nil, 0, err
	}
	if len(data) >= 8 { // the file's size, then the bytes
		return data[8:], int64(binary.LittleEndian.Uint64(data)), nil
	}
	var out struct {
		Size   int64  `json:"size"`
		Base64 string `json:"base64"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, 0, err
	}
	data, err = decodeB64(out.Base64)
	return data, out.Size, err
}

type mediaAPI struct{}

// Media runs host media tools on files under a media root (server.media).
var Media mediaAPI

// IndexFile describes one local media file. Size and Modified (Unix ms)
// are optional directory-listing hints, checked independently by the host.
type IndexFile struct {
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Modified int64  `json:"modified"`
}

// IndexKeyframes queues up to 128 files without blocking on media reads.
// The count is the number newly queued, not completed.
func (mediaAPI) IndexKeyframes(files []IndexFile) (int, error) {
	var count int
	err := Call("media.indexKeyframes", map[string]any{"files": files}, &count)
	return count, err
}

// Probe returns ffprobe's JSON (-show_format -show_streams -show_chapters)
// as raw JSON. Code "Unavailable" when ffprobe is not installed.
func (mediaAPI) Probe(path string) ([]byte, error) {
	var raw rawJSON
	err := Call("media.probe", map[string]any{"path": path}, &raw)
	return raw, err
}

// ExtractImage grabs a JPEG frame at atSeconds (or an attached picture when
// stream >= 0), scaled to maxWidth.
func (mediaAPI) ExtractImage(path string, atSeconds float64, stream int, maxWidth int) ([]byte, error) {
	var out struct {
		Base64 string `json:"base64"`
	}
	if err := Call("media.extractImage", map[string]any{"path": path, "atSeconds": atSeconds, "stream": stream, "maxWidth": maxWidth}, &out); err != nil {
		return nil, err
	}
	return decodeB64(out.Base64)
}

// ExtractOptions selects the frame Media.Extract returns.
type ExtractOptions struct {
	// AtSeconds is the position of a video frame.
	AtSeconds float64 `json:"atSeconds,omitempty"`
	// Stream is an attached-picture stream index, or -1 for the first
	// video stream. Set it explicitly: 0 is a valid stream index.
	Stream int `json:"stream"`
	// MaxWidth and MaxHeight bound the JPEG, keeping the aspect ratio
	// (0 = no limit). MaxHeight needs the "media.scenes" capability.
	MaxWidth  int `json:"maxWidth,omitempty"`
	MaxHeight int `json:"maxHeight,omitempty"`
	// Still marks a still image (HEIF/AVIF): the host assembles its tile
	// grid instead of returning the first tile. Needs "media.scenes".
	Still bool `json:"still,omitempty"`
}

// Extract returns one JPEG frame as ExtractOptions describe. Use Stream -1
// for the first video stream.
func (mediaAPI) Extract(path string, options ExtractOptions) ([]byte, error) {
	var out struct {
		Base64 string `json:"base64"`
	}
	args := map[string]any{"path": path, "stream": options.Stream, "maxWidth": options.MaxWidth, "maxHeight": options.MaxHeight, "still": options.Still}
	if options.AtSeconds > 0 {
		args["atSeconds"] = options.AtSeconds
	}
	if err := Call("media.extractImage", args, &out); err != nil {
		return nil, err
	}
	return decodeB64(out.Base64)
}

// ConvertOptions is a media.convert request: TranscodeBody's encoder
// fields (Output, JobID and the HLS fields do not apply) plus To, the
// output's path on the private disk (DiskPath, /data). To's folder must
// exist; an existing file is replaced.
type ConvertOptions struct {
	TranscodeBody
	To string `json:"to"`
	// MaxBytes caps the output's size. 0 means 4 × the input's size, at
	// least 64 MiB. The agent reserves the cap (or the free space, when
	// less) in the disk quota for the whole conversion; an output that
	// reaches it fails with code NoSpace.
	MaxBytes int64 `json:"maxBytes,omitempty"`
}

// Convert runs ffmpeg on the host and writes a complete file (MP4 with its
// index first) to the private disk, counted against its quota. It returns
// the size in bytes. Needs server.media "transcode", server.disk and the
// "media.convert" capability. In service mode only the calling goroutine
// waits; a long conversion is best started outside a request handler or
// shared between requests.
func (mediaAPI) Convert(options ConvertOptions) (int64, error) {
	var out struct {
		Bytes int64 `json:"bytes"`
	}
	err := Call("media.convert", options, &out)
	return out.Bytes, err
}

// SceneOptions tunes Media.SceneChanges.
type SceneOptions struct {
	// Threshold is the scene score (0 to 1, exclusive) a frame must exceed;
	// 0 means 0.35.
	Threshold float64 `json:"threshold,omitempty"`
	// Limit caps the result (1 to 1000); 0 means 120.
	Limit int `json:"limit,omitempty"`
	// KeyframesOnly decodes key frames only: much cheaper on long or
	// high-resolution recordings, at the cost of missing cuts between them.
	KeyframesOnly bool `json:"keyframesOnly,omitempty"`
}

// SceneChanges returns the timestamps (seconds) of scene cuts in the first
// video stream, in order. Requires the "media.scenes" capability.
func (mediaAPI) SceneChanges(path string, options SceneOptions) ([]float64, error) {
	var out struct {
		Seconds []float64 `json:"seconds"`
	}
	args := map[string]any{"path": path, "keyframesOnly": options.KeyframesOnly}
	if options.Threshold > 0 {
		args["threshold"] = options.Threshold
	}
	if options.Limit > 0 {
		args["limit"] = options.Limit
	}
	if err := Call("media.sceneChanges", args, &out); err != nil {
		return nil, err
	}
	return out.Seconds, nil
}

// ExtractSubtitle converts a subtitle stream (or an external subtitle file
// when stream < 0) to format "vtt", "srt" or "ass".
func (mediaAPI) ExtractSubtitle(path string, stream int, format string) ([]byte, error) {
	var out struct {
		Base64 string `json:"base64"`
	}
	if err := Call("media.extractSubtitle", map[string]any{"path": path, "stream": stream, "format": format}, &out); err != nil {
		return nil, err
	}
	return decodeB64(out.Base64)
}

// StopTranscode ends a host transcode job.
func (mediaAPI) StopTranscode(jobID string) error {
	return Call("media.stopTranscode", map[string]any{"jobId": jobID}, nil)
}

// ImageSource names an image by media path, blob key or inline bytes.
type ImageSource struct {
	Path   string `json:"path,omitempty"`
	Blob   string `json:"blob,omitempty"`
	Base64 string `json:"base64,omitempty"`
}

// ImageResult is a resized image.
type ImageResult struct {
	Data   []byte
	Width  int
	Height int
	Mime   string
}

type imageAPI struct{}

// Image decodes, resizes and encodes images on the host (no permission
// beyond access to the source).
var Image imageAPI

// Resize scales to fit within maxWidth x maxHeight (0 = unbounded) and
// encodes format "jpeg", "png" or "webp" (webp may fall back to jpeg).
func (imageAPI) Resize(src ImageSource, maxWidth, maxHeight, quality int, format string) (*ImageResult, error) {
	var out struct {
		Base64 string `json:"base64"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Mime   string `json:"mime"`
	}
	if err := Call("image.resize", map[string]any{"source": src, "maxWidth": maxWidth, "maxHeight": maxHeight, "quality": quality, "format": format}, &out); err != nil {
		return nil, err
	}
	data, err := decodeB64(out.Base64)
	if err != nil {
		return nil, err
	}
	return &ImageResult{Data: data, Width: out.Width, Height: out.Height, Mime: out.Mime}, nil
}

// ResizeOptions is Image.ResizeWith's request. Zero bounds are unbounded;
// images are never enlarged.
type ResizeOptions struct {
	MaxWidth, MaxHeight int
	// Quality is the JPEG quality (0 = 85).
	Quality int
	// Format is "jpeg" (default), "png" or "webp".
	Format string
	// Crop keeps this rectangle (pixels of the displayed, EXIF-oriented
	// image) before scaling; it is clipped to the image. Needs the
	// "image.crop" capability.
	Crop *CropRect
	// Fill covers MaxWidth x MaxHeight exactly, cropping around the
	// center. Needs "image.crop".
	Fill bool
}

// CropRect is a pixel rectangle.
type CropRect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// ResizeWith is Resize with cropping and fill.
func (imageAPI) ResizeWith(src ImageSource, options ResizeOptions) (*ImageResult, error) {
	var out struct {
		Base64 string `json:"base64"`
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Mime   string `json:"mime"`
	}
	args := map[string]any{"source": src, "maxWidth": options.MaxWidth, "maxHeight": options.MaxHeight, "quality": options.Quality, "format": options.Format}
	if options.Crop != nil {
		args["crop"] = options.Crop
	}
	if options.Fill {
		args["fill"] = true
	}
	if err := Call("image.resize", args, &out); err != nil {
		return nil, err
	}
	data, err := decodeB64(out.Base64)
	if err != nil {
		return nil, err
	}
	return &ImageResult{Data: data, Width: out.Width, Height: out.Height, Mime: out.Mime}, nil
}

// Info returns an image's size without decoding pixels on the guest.
func (imageAPI) Info(src ImageSource) (width, height int, mime string, err error) {
	var out struct {
		Width  int    `json:"width"`
		Height int    `json:"height"`
		Mime   string `json:"mime"`
	}
	err = Call("image.info", map[string]any{"source": src}, &out)
	return out.Width, out.Height, out.Mime, err
}

type rawJSON []byte

func (r *rawJSON) UnmarshalJSON(data []byte) error {
	*r = append((*r)[:0], data...)
	return nil
}

func decodeB64(s string) ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, &Error{Code: "Internal", Message: "invalid base64 from host: " + err.Error()}
	}
	return data, nil
}
