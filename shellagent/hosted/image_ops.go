package hosted

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"

	"github.com/amitbet/dynapp-agent/shellagent/imaging"
)

// Host image decoding and scaling (image.info, image.resize) through the
// shared imaging package: pure Go, with TurboJPEG for JPEG sources when the
// library ships beside the agent.

const (
	maxImageSourceBytes = 64 << 20
	maxImagePixels      = 40_000_000
	maxImageOutput      = 8 << 20
)

type imageSource struct {
	Path   string `json:"path"`
	Blob   string `json:"blob"`
	Base64 string `json:"base64"`
}

// imageBytes loads a source; each kind needs the permission that reads it.
func (h *hostAPI) imageBytes(src imageSource) ([]byte, error) {
	set := 0
	for _, value := range []string{src.Path, src.Blob, src.Base64} {
		if value != "" {
			set++
		}
	}
	if set != 1 {
		return nil, invalid("source must have exactly one of path, blob or base64")
	}
	switch {
	case src.Path != "":
		file, info, err := h.openFile(src.Path)
		if err != nil {
			return nil, err
		}
		defer file.Close()
		if info.Size() > maxImageSourceBytes {
			return nil, invalid("the image is larger than %d MiB", maxImageSourceBytes>>20)
		}
		return io.ReadAll(file)
	case src.Blob != "":
		if !h.spec.Has(PermBlobs) {
			return nil, denied(PermBlobs)
		}
		dataPath, _, err := h.blobPaths(src.Blob)
		if err != nil {
			return nil, err
		}
		h.blobMu.Lock()
		defer h.blobMu.Unlock()
		info, err := os.Stat(dataPath)
		if err != nil {
			return nil, &hostError{Code: "NotFound", Message: "no such blob"}
		}
		if info.Size() > maxImageSourceBytes {
			return nil, invalid("the image is larger than %d MiB", maxImageSourceBytes>>20)
		}
		return os.ReadFile(dataPath)
	}
	data, err := base64.StdEncoding.DecodeString(src.Base64)
	if err != nil {
		return nil, invalid("source.base64 is not base64")
	}
	return data, nil
}

func (h *hostAPI) imageOp(ctx context.Context, op string, payload json.RawMessage) (any, error) {
	var args struct {
		Source    imageSource `json:"source"`
		MaxWidth  json.Number `json:"maxWidth"`
		MaxHeight json.Number `json:"maxHeight"`
		Quality   json.Number `json:"quality"`
		Format    string      `json:"format"`
	}
	if err := decodeArgs(payload, &args); err != nil {
		return nil, err
	}
	data, err := h.imageBytes(args.Source)
	if err != nil {
		return nil, err
	}
	if op == "image.info" {
		width, height, mime, err := imaging.Info(data)
		if err != nil {
			return nil, imageError(err)
		}
		return map[string]any{"width": width, "height": height, "mime": mime}, nil
	}
	maxWidth, err := optionalInt(args.MaxWidth, 0, 16384)
	if err != nil {
		return nil, invalid("maxWidth must be 0 to 16384")
	}
	maxHeight, err := optionalInt(args.MaxHeight, 0, 16384)
	if err != nil {
		return nil, invalid("maxHeight must be 0 to 16384")
	}
	quality, err := optionalInt(args.Quality, 0, 100)
	if err != nil {
		return nil, invalid("quality must be 1 to 100")
	}
	result, err := imaging.Resize(ctx, data, imaging.Options{MaxWidth: maxWidth, MaxHeight: maxHeight, Quality: quality, Format: args.Format, MaxPixels: maxImagePixels})
	if err != nil {
		return nil, imageError(err)
	}
	if len(result.Data) > maxImageOutput {
		return nil, invalid("the result is larger than %d MiB", maxImageOutput>>20)
	}
	return map[string]any{"base64": base64.StdEncoding.EncodeToString(result.Data), "width": result.Width, "height": result.Height, "mime": result.Mime}, nil
}

func imageError(err error) error {
	switch {
	case errors.Is(err, imaging.ErrUnsupported):
		return &hostError{Code: "UnsupportedImage", Message: err.Error()}
	case errors.Is(err, imaging.ErrTooLarge):
		return invalid("the image has more than %d pixels", maxImagePixels)
	case errors.Is(err, imaging.ErrInvalid):
		return invalid("%s", err.Error())
	}
	return &hostError{Code: "Error", Message: err.Error()}
}

func optionalInt(value json.Number, low, high int64) (int, error) {
	if value == "" {
		return 0, nil
	}
	n, err := value.Int64()
	if err != nil {
		f, ferr := value.Float64()
		if ferr != nil {
			return 0, err
		}
		n = int64(f)
	}
	if n < low || n > high {
		return 0, errors.New("out of range")
	}
	return int(n), nil
}
