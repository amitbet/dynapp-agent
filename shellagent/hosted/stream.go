package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// Host-streamed response bodies (section 4c): instead of json/body/
// bodyBase64, handle may return exactly one of file, blob, asset or
// transcode, and the host streams the bytes itself.

type streamedResponse struct {
	Status     *float64        `json:"status"`
	Headers    map[string]any  `json:"headers"`
	JSON       json.RawMessage `json:"json"`
	Body       *string         `json:"body"`
	BodyBase64 *string         `json:"bodyBase64"`
	File       *struct {
		Path string `json:"path"`
		// GuestPath (a path under a Wasm mount) wins over Path when set.
		GuestPath   string `json:"guestPath"`
		ContentType string `json:"contentType"`
		Download    string `json:"download"`
		// Size and ModTimeUnixNano, when set, are the file the guest
		// checked (its fstat); the host serves the file only if the one
		// it opens still matches (see fileMatches).
		Size            *int64 `json:"size"`
		ModTimeUnixNano int64  `json:"modTimeUnixNano"`
	} `json:"file"`
	Blob *struct {
		Key         string `json:"key"`
		ContentType string `json:"contentType"`
	} `json:"blob"`
	Asset *struct {
		Archive     string `json:"archive"`
		Path        string `json:"path"`
		ContentType string `json:"contentType"`
	} `json:"asset"`
	Transcode *transcodeSpec `json:"transcode"`
}

// writeStreamed serves a streamed body. handled is false when the response
// has none (the caller writes it as usual). err is for the log; the client
// already has an answer.
func (s *server) writeStreamed(w http.ResponseWriter, r *http.Request, raw json.RawMessage, public bool) (handled bool, err error) {
	var response streamedResponse
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &response) != nil {
		return false, nil
	}
	count := 0
	for _, set := range []bool{response.File != nil, response.Blob != nil, response.Asset != nil, response.Transcode != nil} {
		if set {
			count++
		}
	}
	if count == 0 {
		return false, nil
	}
	if count > 1 || len(response.JSON) > 0 && string(response.JSON) != "null" || response.Body != nil || response.BodyBase64 != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
		return true, errors.New("a response may set only one of file, blob, asset, transcode, json, body and bodyBase64")
	}
	status := http.StatusOK
	if response.Status != nil {
		status = int(*response.Status)
		if float64(status) != *response.Status || status < 200 || status > 599 {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
			return true, fmt.Errorf("invalid status %v", *response.Status)
		}
	}
	applyGuestHeaders(w.Header(), response.Headers, public)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	host := s.currentHost()
	switch {
	case response.File != nil:
		var file *os.File
		var info os.FileInfo
		var err error
		switch {
		case response.File.GuestPath != "":
			file, info, err = host.openGuestFile(response.File.GuestPath)
		case !host.spec.Has(PermFiles):
			err = denied(PermFiles)
		default:
			file, info, err = host.openFile(response.File.Path)
		}
		if err != nil {
			return true, writeHostError(w, err)
		}
		defer file.Close()
		if !fileMatches(info, response.File.Size, response.File.ModTimeUnixNano) {
			// Replaced (or changed) between the guest's check and this
			// open: never serve content the guest did not validate.
			w.Header().Set("Retry-After", "1")
			return true, writeHostError(w, &hostError{Code: "Unavailable", Message: "the file changed after the server checked it; retry the request"})
		}
		contentType := response.File.ContentType
		if contentType == "" {
			contentType = contentTypeFor(info.Name())
		}
		if response.File.Download != "" {
			if disposition := mime.FormatMediaType("attachment", map[string]string{"filename": response.File.Download}); disposition != "" {
				w.Header().Set("Content-Disposition", disposition)
			}
		}
		serveContent(w, r, status, contentType, fileETag(info.Size(), info.ModTime()), info.ModTime(), info.Size(), file)
		return true, nil
	case response.Blob != nil:
		if !host.spec.Has(PermBlobs) {
			return true, writeHostError(w, denied(PermBlobs))
		}
		file, info, mimeType, err := host.openBlob(response.Blob.Key)
		if err != nil {
			return true, writeHostError(w, err)
		}
		defer file.Close()
		contentType := response.Blob.ContentType
		if contentType == "" {
			contentType = mimeType
		}
		serveContent(w, r, status, contentType, fileETag(info.Size(), info.ModTime()), info.ModTime(), info.Size(), file)
		return true, nil
	case response.Asset != nil:
		return true, writeHostError(w, host.assets.serveFile(w, r, status, response.Asset.Archive, response.Asset.Path, response.Asset.ContentType))
	}
	return true, s.serveTranscode(w, r, host, status, response.Transcode)
}

// serveContent uses http.ServeContent (Range, If-Range, HEAD, ETag) for a
// 200; another guest status sends the whole body with that status.
// A Content-Type the guest set wins over contentType.
func serveContent(w http.ResponseWriter, r *http.Request, status int, contentType, etag string, modified time.Time, size int64, content io.ReadSeeker) {
	if contentType != "" && w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if status == http.StatusOK {
		if w.Header().Get("ETag") == "" {
			w.Header().Set("ETag", etag)
		}
		http.ServeContent(w, r, "", modified, content)
		return
	}
	// No Range, validators or 304 on another status: the whole body.
	w.Header().Del("Accept-Ranges")
	w.Header().Set("Content-Length", fmt.Sprint(size))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, io.LimitReader(content, size))
	}
}

func fileETag(size int64, modified time.Time) string {
	return fmt.Sprintf(`"%x-%x"`, size, modified.UnixNano())
}

// fileMatches reports whether info is the file a response's identity
// precondition describes: the same size and modification time (each only
// when given).
func fileMatches(info os.FileInfo, size *int64, modTimeUnixNano int64) bool {
	return (size == nil || info.Size() == *size) && (modTimeUnixNano == 0 || info.ModTime().UnixNano() == modTimeUnixNano)
}

// writeHostError answers a failed streamed body with a JSON error and the
// matching status. It returns err for logging.
func writeHostError(w http.ResponseWriter, err error) error {
	if err == nil {
		return nil
	}
	status := http.StatusInternalServerError
	code := "Error"
	var he *hostError
	if errors.As(err, &he) {
		code = he.Code
		switch he.Code {
		case "PermissionDenied":
			status = http.StatusForbidden
		case "NotFound":
			status = http.StatusNotFound
		case "InvalidArgument":
			status = http.StatusBadRequest
		case "Unavailable", "TooManyJobs":
			status = http.StatusServiceUnavailable
		case "Timeout":
			status = http.StatusGatewayTimeout
		}
	}
	w.Header().Del("Content-Disposition")
	w.Header().Del("ETag")
	writeJSON(w, status, map[string]string{"error": err.Error(), "code": code})
	return err
}

// openBlob opens a blob's data file for streaming.
func (h *hostAPI) openBlob(key string) (*os.File, os.FileInfo, string, error) {
	dataPath, metaPath, err := h.blobPaths(key)
	if err != nil {
		return nil, nil, "", err
	}
	file, err := os.Open(dataPath)
	if err != nil {
		return nil, nil, "", &hostError{Code: "NotFound", Message: "no such blob"}
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, "", &hostError{Code: "StorageError", Message: "the blob is not a regular file"}
	}
	mimeType := "application/octet-stream"
	if raw, err := os.ReadFile(metaPath); err == nil {
		var meta struct {
			Mime string `json:"mime"`
		}
		if json.Unmarshal(raw, &meta) == nil && meta.Mime != "" {
			mimeType = meta.Mime
		}
	}
	return file, info, mimeType, nil
}

// serveTranscode runs ffmpeg for a transcode body. The job slot is
// reserved before the file is opened or probed.
func (s *server) serveTranscode(w http.ResponseWriter, r *http.Request, host *hostAPI, status int, spec *transcodeSpec) error {
	if !host.spec.Has(PermMedia) || !host.spec.MediaTranscode() || host.media == nil {
		return writeHostError(w, &hostError{Code: "PermissionDenied", Message: "this server does not declare server.media with transcode"})
	}
	if err := spec.validate(); err != nil {
		return writeHostError(w, err)
	}
	path, err := host.resolveFile(spec.Path)
	if err != nil {
		return writeHostError(w, notFoundHostError(err))
	}
	if spec.Output == "hls-remux" {
		return host.serveRemux(w, r, status, spec)
	}
	tools := host.tools()
	if tools.FFmpeg == "" {
		return writeHostError(w, errMediaUnavailable("ffmpeg"))
	}
	if spec.BurnSubtitle != nil && tools.FFprobe == "" {
		return writeHostError(w, errMediaUnavailable("ffprobe"))
	}
	if spec.Output == "hls-audio" {
		input, err := host.openMediaInput(spec.Path, false)
		if err != nil {
			return writeHostError(w, err)
		}
		plan, err := host.media.remux.get(r.Context(), input.files[0], spec)
		input.close()
		if err != nil {
			if r.Context().Err() != nil {
				return r.Context().Err()
			}
			return writeHostError(w, &hostError{Code: "NotFound", Message: "audio conversion index unavailable"})
		}
		if spec.SegmentIndex >= len(plan.durations) {
			return writeHostError(w, &hostError{Code: "NotFound", Message: fmt.Sprintf("audio segment %d outside playlist of %d", spec.SegmentIndex, len(plan.durations))})
		}
		spec.audioBoundaries = plan.boundaries
		spec.copyHEVC = plan.copyHEVC
	}
	key := spec.key(filepath.Join(path.root.real, path.rel))
	source := func(ctx context.Context, job *mediaJob) error {
		input, err := host.openMediaInput(spec.Path, spec.BurnSubtitle != nil)
		if err != nil {
			return err
		}
		if !job.setInput(input) {
			return &hostError{Code: "MediaError", Message: "the transcode was stopped"}
		}
		if spec.BurnSubtitle != nil && !job.planned {
			streams, err := probeStreams(ctx, tools.FFprobe, input)
			if err != nil {
				return err
			}
			if job.burn, err = planBurn(streams, *spec.BurnSubtitle); err != nil {
				return err
			}
			job.planned = true
		}
		return nil
	}
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", spec.mime())
	}
	if spec.Output == "hls" || spec.Output == "hls-audio" {
		segment, err := host.media.segment(r.Context(), tools.FFmpeg, key, spec, source)
		if err != nil {
			return writeHostError(w, err)
		}
		file, err := os.Open(segment)
		if err != nil {
			return writeHostError(w, &hostError{Code: "NotFound", Message: "the segment was removed"})
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			return writeHostError(w, err)
		}
		if w.Header().Get("Cache-Control") == "" {
			w.Header().Set("Cache-Control", "no-cache")
		}
		serveContent(w, r, status, "", fileETag(info.Size(), info.ModTime()), info.ModTime(), info.Size(), file)
		return nil
	}
	w.Header().Set("Accept-Ranges", "none")
	if r.Method == http.MethodHead {
		w.WriteHeader(status)
		return nil
	}
	started := false
	err = host.media.progressive(r.Context(), tools.FFmpeg, key, spec, source, func(stdout *os.File) error {
		buffer := make([]byte, 64<<10)
		flusher, _ := w.(http.Flusher)
		for {
			n, readErr := stdout.Read(buffer)
			if n > 0 {
				if !started {
					w.WriteHeader(status)
					started = true
				}
				if _, err := w.Write(buffer[:n]); err != nil {
					return err
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					if !started {
						return &hostError{Code: "MediaError", Message: "the transcoder produced no output"}
					}
					return nil
				}
				return readErr
			}
		}
	})
	if err != nil && !started {
		return writeHostError(w, err)
	}
	return err
}
