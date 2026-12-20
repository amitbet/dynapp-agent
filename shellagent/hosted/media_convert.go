package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/shellagent/proc"
)

// media.convert (capability media.convert): ffmpeg converts a file under a
// server.files root into a file on the server's private disk
// (server.disk, /data), for example a browser-playable MP4 a server keeps
// as a cache and serves with Range through a file{guestPath} response.
// The encoder settings are the transcode ones; the output is a complete
// file (MP4 with the index at the front), not a stream.

const (
	// convertTimeout bounds one conversion.
	convertTimeout = 2 * time.Hour
	convertTmpDir  = ".convert"
)

type convertArgs struct {
	transcodeSpec
	// To is the output's guest path under /data. Its folder must exist.
	To string `json:"to"`
}

func (h *hostAPI) mediaConvert(ctx context.Context, payload json.RawMessage) (any, error) {
	if !h.spec.Has(PermMedia) {
		return nil, denied(PermMedia)
	}
	if !h.spec.MediaTranscode() {
		return nil, &hostError{Code: "PermissionDenied", Message: "server.media does not allow transcode"}
	}
	if h.spec.DiskQuotaBytes() == 0 {
		return nil, denied(PermDisk)
	}
	var args convertArgs
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	t := &args.transcodeSpec
	if t.JobID == "" {
		t.JobID = "convert"
	}
	if t.Output != "" && t.Output != "file" {
		return nil, invalid(`media.convert output must be "file" or empty`)
	}
	t.Output = "progressive"
	if err := t.validate(); err != nil {
		return nil, err
	}
	if t.BurnSubtitle != nil {
		return nil, invalid("media.convert does not burn subtitles")
	}
	if (t.VideoCodec == "h264" || t.VideoCodec == "hevc") && t.MaxWidth == 0 && t.MaxHeight == 0 {
		// 4:2:0 needs even dimensions; the scale filter rounds odd ones.
		t.MaxWidth, t.MaxHeight = 7680, 4320
	}
	rel, err := diskRelative(args.To)
	if err != nil {
		return nil, err
	}
	root, quota, err := h.diskFolder()
	if err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	disk, err := os.OpenRoot(root.real)
	if err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	defer disk.Close()
	if info, err := disk.Stat(path.Dir(rel)); err != nil || !info.IsDir() {
		return nil, &hostError{Code: "NotFound", Message: "the folder of " + args.To + " does not exist"}
	}
	tools := h.tools()
	if tools.FFmpeg == "" {
		return nil, errMediaUnavailable("ffmpeg")
	}
	input, err := h.openMediaInput(t.Path, false)
	if err != nil {
		return nil, err
	}
	defer input.close()

	// ffmpeg writes a temporary file inside the disk folder, capped at the
	// free space; the result is charged and moved into place under the
	// quota's lock.
	if err := disk.MkdirAll(convertTmpDir, 0o700); err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	used, limit := quota.usage()
	free := limit - used - 2*diskEntryBytes
	if free <= 0 {
		return nil, &hostError{Code: "NoSpace", Message: "the server's disk is full"}
	}
	tmpRel := path.Join(convertTmpDir, fmt.Sprintf("%d.%s", time.Now().UnixNano(), t.Container))
	tmpReal := filepath.Join(root.real, filepath.FromSlash(tmpRel))
	defer disk.Remove(tmpRel)
	ffArgs := convertFFmpegArgs(t, input.arg, tmpReal, free)
	if err := runConvert(ctx, tools.FFmpeg, input.extraFiles(), ffArgs); err != nil {
		return nil, err
	}
	info, err := disk.Lstat(tmpRel)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, &hostError{Code: "MediaError", Message: "ffmpeg produced no output"}
	}
	if info.Size() >= free {
		// -fs stops ffmpeg cleanly at the limit: the file is cut short.
		return nil, &hostError{Code: "NoSpace", Message: "the converted file does not fit on the server's disk"}
	}
	quota.mu.Lock()
	defer quota.mu.Unlock()
	var freed int64
	if old, err := disk.Lstat(rel); err == nil {
		if old.IsDir() {
			return nil, invalid("%s is a folder", args.To)
		}
		freed = entrySize(old)
	}
	growth := entrySize(info) - freed
	if growth > 0 && quota.used+growth > quota.limit {
		return nil, &hostError{Code: "NoSpace", Message: "the converted file does not fit on the server's disk"}
	}
	if err := disk.Rename(tmpRel, rel); err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	quota.used = max(0, quota.used+growth)
	return map[string]any{"bytes": info.Size(), "mime": containers[t.Container].mime}, nil
}

// diskRelative turns a /data guest path into a path relative to the disk
// folder, refusing the folder itself, "..", and the converter's own
// temporary folder.
func diskRelative(guest string) (string, error) {
	if guest == "" || strings.ContainsRune(guest, 0) || !strings.HasPrefix(guest, diskGuestPath+"/") {
		return "", invalid("to must be a file under %s", diskGuestPath)
	}
	clean := path.Clean(guest)
	if clean != guest && clean+"/" != guest {
		return "", invalid("to must be a clean path")
	}
	rel, ok := strings.CutPrefix(clean, diskGuestPath+"/")
	if !ok || rel == "" || rel == "." || strings.HasPrefix(rel, "../") || rel == convertTmpDir || strings.HasPrefix(rel, convertTmpDir+"/") {
		return "", invalid("to must be a file under %s", diskGuestPath)
	}
	return rel, nil
}

// convertFFmpegArgs reuses the progressive transcode command line, writing
// a complete file (index first for MP4) of at most limit bytes.
func convertFFmpegArgs(t *transcodeSpec, input, output string, limit int64) []string {
	args := buildTranscodeArgs(t, input, nil, 0)
	// Drop the streaming tail: [-f muxer] [-movflags …] -protocol_whitelist pipe pipe:1.
	if i := indexOf(args, "-f"); i >= 0 {
		args = args[:i]
	}
	args = append(args, "-fs", strconv.FormatInt(limit, 10), "-f", containers[t.Container].muxer)
	if t.Container == "mp4" {
		args = append(args, "-movflags", "+faststart")
	}
	return append(args, "-y", "-protocol_whitelist", "file", "file:"+output)
}

func indexOf(list []string, value string) int {
	for i := len(list) - 1; i >= 0; i-- {
		if list[i] == value {
			return i
		}
	}
	return -1
}

func runConvert(ctx context.Context, ffmpeg string, files []*os.File, args []string) error {
	ctx, cancel := context.WithTimeout(ctx, convertTimeout)
	defer cancel()
	if err := acquireMediaProcess(ctx, convertTimeout); err != nil {
		return err
	}
	defer releaseMediaProcess()
	command := exec.CommandContext(ctx, ffmpeg, args...)
	command.ExtraFiles = files
	var stderr tailBuffer
	command.Stderr = &stderr
	stop, err := proc.StartChild(command)
	if err != nil {
		return &hostError{Code: "Unavailable", Message: err.Error()}
	}
	waitErr := command.Wait()
	if ctx.Err() != nil {
		stop()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return &hostError{Code: "Timeout", Message: "ffmpeg took too long"}
		}
		return &hostError{Code: "Canceled", Message: "the conversion was canceled"}
	}
	if waitErr != nil {
		message := strings.TrimSpace(stderr.String())
		if message == "" {
			message = waitErr.Error()
		}
		return &hostError{Code: "MediaError", Message: message}
	}
	return nil
}
