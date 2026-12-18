package hosted

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif" // decoders for image.info / image.resize
	"image/jpeg"
	"image/png"
	"io"
	"os"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// Host image decoding and scaling (image.info, image.resize), pure Go.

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

var imageMimes = map[string]string{"jpeg": "image/jpeg", "png": "image/png", "gif": "image/gif", "webp": "image/webp", "bmp": "image/bmp"}

func (h *hostAPI) imageOp(op string, payload json.RawMessage) (any, error) {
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
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, &hostError{Code: "UnsupportedImage", Message: "not a supported image: " + err.Error()}
	}
	if op == "image.info" {
		return map[string]any{"width": config.Width, "height": config.Height, "mime": imageMimes[format]}, nil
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
	if quality == 0 {
		quality = 85
	}
	if int64(config.Width)*int64(config.Height) > maxImagePixels {
		return nil, invalid("the image has more than %d pixels", maxImagePixels)
	}
	return resizeImage(data, maxWidth, maxHeight, quality, args.Format)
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

// fitWithin scales width x height down (never up) to fit the bounds; a zero
// bound is unbounded.
func fitWithin(width, height, maxWidth, maxHeight int) (int, int) {
	scale := 1.0
	if maxWidth > 0 && width > maxWidth {
		scale = float64(maxWidth) / float64(width)
	}
	if maxHeight > 0 && float64(height)*scale > float64(maxHeight) {
		scale = float64(maxHeight) / float64(height)
	}
	if scale >= 1 {
		return width, height
	}
	return max(1, int(float64(width)*scale+0.5)), max(1, int(float64(height)*scale+0.5))
}

func resizeImage(data []byte, maxWidth, maxHeight, quality int, format string) (any, error) {
	switch format {
	case "", "jpeg", "png", "webp":
	default:
		return nil, invalid(`format must be "jpeg", "png" or "webp"`)
	}
	source, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, &hostError{Code: "UnsupportedImage", Message: "could not decode the image: " + err.Error()}
	}
	bounds := source.Bounds()
	width, height := fitWithin(bounds.Dx(), bounds.Dy(), maxWidth, maxHeight)
	var scaled image.Image = source
	if width != bounds.Dx() || height != bounds.Dy() {
		target := image.NewRGBA(image.Rect(0, 0, width, height))
		draw.BiLinear.Scale(target, target.Bounds(), source, bounds, draw.Src, nil)
		scaled = target
	}
	var out bytes.Buffer
	mime := "image/jpeg"
	switch format {
	case "png":
		mime = "image/png"
		err = png.Encode(&out, scaled)
	default:
		// There is no pure-Go WebP encoder; webp falls back to JPEG (the
		// result's mime says which).
		err = jpeg.Encode(&out, flatten(scaled), &jpeg.Options{Quality: quality})
	}
	if err != nil {
		return nil, &hostError{Code: "Error", Message: err.Error()}
	}
	if out.Len() > maxImageOutput {
		return nil, invalid("the result is larger than %d MiB", maxImageOutput>>20)
	}
	return map[string]any{"base64": base64.StdEncoding.EncodeToString(out.Bytes()), "width": width, "height": height, "mime": mime}, nil
}

// flatten draws an image with transparency onto white for JPEG.
func flatten(src image.Image) image.Image {
	if opaque, ok := src.(interface{ Opaque() bool }); ok && opaque.Opaque() {
		return src
	}
	bounds := src.Bounds()
	target := image.NewRGBA(bounds)
	draw.Draw(target, bounds, image.White, image.Point{}, draw.Src)
	draw.Draw(target, bounds, src, bounds.Min, draw.Over)
	return target
}
