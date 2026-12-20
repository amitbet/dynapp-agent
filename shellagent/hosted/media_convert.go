package hosted

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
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
	// convertMinCap is the smallest default output cap; the default is
	// convertInputFactor times the input's size, at least this.
	convertMinCap      = 64 << 20
	convertInputFactor = 4
)

type convertArgs struct {
	transcodeSpec
	// To is the output's guest path under /data. Its folder must exist.
	To string `json:"to"`
	// MaxBytes caps the output (0: max(4 × the input's size, 64 MiB)).
	MaxBytes int64 `json:"maxBytes"`
}

// Disk space for a conversion: before ffmpeg starts, the conversion
// reserves its output cap in the disk quota (at most the space that is
// free and not reserved by another conversion), so concurrent conversions
// and the guest's own writes cannot together pass the quota. ffmpeg's -fs
// stops at the reservation; an output that reaches it fails with NoSpace.
// ffmpeg writes into the staging folder beside the disk folder (same file
// system, invisible to the guest), and the finished file is moved into
// place under the quota's lock, where its actual size is charged and the
// reservation given back. Every other exit gives the reservation back too.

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
	if args.MaxBytes < 0 {
		return nil, invalid("maxBytes must not be negative")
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

	inputSize := int64(0)
	if info, err := input.files[0].Stat(); err == nil {
		inputSize = info.Size()
	}
	limit, capReason := args.MaxBytes, "maxBytes"
	if limit == 0 {
		limit, capReason = max(convertInputFactor*inputSize, convertMinCap), fmt.Sprintf("the default (%d × the input's size, at least %d MiB)", convertInputFactor, convertMinCap>>20)
	}
	if _, quotaBytes := quota.usage(); limit > quotaBytes {
		limit = quotaBytes
	}
	reserved := quota.reserve(limit + diskEntryBytes)
	defer func() { quota.unreserve(reserved) }()
	if reserved < limit+diskEntryBytes {
		limit, capReason = reserved-diskEntryBytes, "the free space on the server's disk"
	}
	if limit <= 0 {
		return nil, &hostError{Code: "NoSpace", Message: "the server's disk is full"}
	}

	staging := h.diskStagingDir()
	if err := os.MkdirAll(staging, 0o700); err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	tmp, err := os.CreateTemp(staging, "convert-*."+t.Container)
	if err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	tmpReal := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpReal)
	ffArgs := convertFFmpegArgs(t, input.arg, tmpReal, limit)
	if err := runConvert(ctx, tools.FFmpeg, input.extraFiles(), ffArgs); err != nil {
		return nil, err
	}
	info, err := os.Lstat(tmpReal)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, &hostError{Code: "MediaError", Message: "ffmpeg produced no output"}
	}
	if info.Size() >= limit {
		// -fs stops ffmpeg cleanly at the limit: the file is cut short.
		return nil, &hostError{Code: "NoSpace", Message: fmt.Sprintf("the converted file reached its cap of %d bytes, set by %s", limit, capReason)}
	}
	destReal, err := diskDestination(disk, root.real, rel)
	if err != nil {
		return nil, err
	}
	quota.mu.Lock()
	defer quota.mu.Unlock()
	quota.unreserveLocked(reserved)
	reserved = 0
	var freed int64
	commit := func() {}
	if old, err := disk.Lstat(rel); err == nil {
		if old.IsDir() {
			return nil, invalid("%s is a folder", args.To)
		}
		freed, commit = quota.removalLocked(old)
	}
	// The reservation covered the new file; replacing one the guest still
	// has open frees nothing until it closes, so check again.
	if growth := entrySize(info) - freed; growth > 0 && quota.used+quota.reserved+growth > quota.limit {
		return nil, &hostError{Code: "NoSpace", Message: "the converted file does not fit on the server's disk"}
	}
	if err := os.Rename(tmpReal, destReal); err != nil {
		return nil, &hostError{Code: "IOError", Message: err.Error()}
	}
	commit()
	quota.used = max(0, quota.used+entrySize(info)-freed)
	return map[string]any{"bytes": info.Size(), "mime": containers[t.Container].mime}, nil
}

// diskRelative turns a /data guest path into a path relative to the disk
// folder, refusing the folder itself and "..".
func diskRelative(guest string) (string, error) {
	if guest == "" || strings.ContainsRune(guest, 0) || !strings.HasPrefix(guest, diskGuestPath+"/") {
		return "", invalid("to must be a file under %s", diskGuestPath)
	}
	clean := path.Clean(guest)
	if clean != guest && clean+"/" != guest {
		return "", invalid("to must be a clean path")
	}
	rel, ok := strings.CutPrefix(clean, diskGuestPath+"/")
	if !ok || rel == "" || rel == "." || strings.HasPrefix(rel, "../") {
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

// diskDestination is the host path of rel (a clean path under the disk
// folder whose parent exists) for a rename from the staging folder, which
// os.Root cannot do across roots. Guests cannot create symlinks, so the
// path is checked component by component through the root (refusing any
// symlink, even one that stays inside) and its parent compared with the
// real folder the host path names.
func diskDestination(disk *os.Root, real, rel string) (string, error) {
	parts := strings.Split(rel, "/")
	for i := 1; i < len(parts); i++ {
		info, err := disk.Lstat(path.Join(parts[:i]...))
		if err != nil || !info.IsDir() {
			return "", &hostError{Code: "NotFound", Message: "the folder of " + diskGuestPath + "/" + rel + " does not exist"}
		}
	}
	if info, err := disk.Lstat(rel); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		return "", invalid("%s/%s is a link", diskGuestPath, rel)
	}
	dest := filepath.Join(real, filepath.FromSlash(rel))
	viaRoot, err := disk.Stat(path.Dir(rel))
	if err != nil {
		return "", &hostError{Code: "NotFound", Message: "the folder of " + diskGuestPath + "/" + rel + " does not exist"}
	}
	direct, err := os.Lstat(filepath.Dir(dest))
	if err != nil || !os.SameFile(viaRoot, direct) {
		return "", errOutsideMounts
	}
	return dest, nil
}
