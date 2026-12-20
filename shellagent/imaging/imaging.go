// Package imaging decodes, orients, scales and encodes images for agent
// features (hosted servers' image.resize, thumbnails). It always works in
// pure Go; for JPEG sources it uses TurboJPEG's scaled DCT decode and its
// encoder when an application-owned libturbojpeg sits beside the agent
// executable, falling back to Go on any failure.
package imaging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif" // decoders
	"image/jpeg"
	"image/png"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

const (
	// DefaultMaxPixels bounds the decoded source (checked from the header
	// before decoding).
	DefaultMaxPixels = 40_000_000
	// MaxInputBytes bounds the encoded source.
	MaxInputBytes = 128 << 20
	maxDimension  = 16384
	// goMemoryBudget bounds one pure-Go resize's working set (decoded
	// source, scaled copy, oriented copy); goConcurrency bounds how many
	// run at once, so the total stays near goConcurrency x goMemoryBudget.
	goMemoryBudget = 256 << 20
	goConcurrency  = 2
)

var goSlots = make(chan struct{}, goConcurrency)

var (
	// ErrUnsupported means the data is not a supported image.
	ErrUnsupported = errors.New("not a supported image")
	// ErrTooLarge means the source exceeds the byte or pixel limit.
	ErrTooLarge = errors.New("the image is too large")
	// ErrInvalid means the options are out of range.
	ErrInvalid = errors.New("invalid image options")
)

// Options describe a resize. A zero bound is unbounded; images are never
// enlarged.
type Options struct {
	MaxWidth, MaxHeight int
	// Quality is the JPEG quality, 1 to 100 (0 = 85).
	Quality int
	// Format is "jpeg" (default), "png" or "webp". There is no pure-Go WebP
	// encoder, so "webp" produces JPEG; Result.Mime says which.
	Format string
	// MaxPixels overrides DefaultMaxPixels.
	MaxPixels int64
	// Crop, when set, keeps only this rectangle of the displayed (EXIF
	// oriented) image before scaling. It is clipped to the image; an
	// empty intersection is ErrInvalid.
	Crop *image.Rectangle
	// Fill scales to cover MaxWidth x MaxHeight (both required) and crops
	// the overflow around the center, so the result is exactly that size
	// (or smaller when the source is).
	Fill bool
}

// Result is an encoded image.
type Result struct {
	Data          []byte
	Width, Height int
	Mime          string
	// Decoder is "turbojpeg" or "go".
	Decoder string
}

var mimes = map[string]string{"jpeg": "image/jpeg", "png": "image/png", "gif": "image/gif", "webp": "image/webp", "bmp": "image/bmp"}

// Info returns the displayed size (after EXIF orientation) and MIME type
// without decoding pixels.
func Info(data []byte) (width, height int, mime string, err error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, "", fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	width, height = config.Width, config.Height
	if format == "jpeg" && swapsAxes(JPEGOrientation(data)) {
		width, height = height, width
	}
	return width, height, mimes[format], nil
}

// Native reports the JPEG fast path in use: "turbojpeg" or "go".
func Native() string {
	if defaultTurboJPEG() != nil {
		return "turbojpeg"
	}
	return "go"
}

// Resize decodes data, applies EXIF orientation, scales it to fit the
// bounds and encodes it.
func Resize(ctx context.Context, data []byte, options Options) (*Result, error) {
	if options.Quality == 0 {
		options.Quality = 85
	}
	if options.MaxPixels <= 0 {
		options.MaxPixels = DefaultMaxPixels
	}
	switch {
	case options.MaxWidth < 0 || options.MaxWidth > maxDimension || options.MaxHeight < 0 || options.MaxHeight > maxDimension:
		return nil, fmt.Errorf("%w: bounds must be 0 to %d", ErrInvalid, maxDimension)
	case options.Quality < 1 || options.Quality > 100:
		return nil, fmt.Errorf("%w: quality must be 1 to 100", ErrInvalid)
	case options.Format != "" && options.Format != "jpeg" && options.Format != "png" && options.Format != "webp":
		return nil, fmt.Errorf(`%w: format must be "jpeg", "png" or "webp"`, ErrInvalid)
	case options.Fill && (options.MaxWidth == 0 || options.MaxHeight == 0):
		return nil, fmt.Errorf("%w: fill needs maxWidth and maxHeight", ErrInvalid)
	case options.Crop != nil && (options.Crop.Dx() < 1 || options.Crop.Dy() < 1):
		return nil, fmt.Errorf("%w: crop must have a positive size", ErrInvalid)
	}
	if len(data) > MaxInputBytes {
		return nil, ErrTooLarge
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	if config.Width < 1 || config.Height < 1 || int64(config.Width) > options.MaxPixels/int64(config.Height) {
		return nil, ErrTooLarge
	}
	orientation := 1
	if format == "jpeg" {
		orientation = JPEGOrientation(data)
	}
	outputJPEG := options.Format != "png"
	if options.Crop != nil || options.Fill {
		return cropGo(ctx, data, orientation, options, outputJPEG)
	}
	if format == "jpeg" {
		if lib := defaultTurboJPEG(); lib != nil {
			if result, err := lib.resize(ctx, data, orientation, options, outputJPEG); err == nil {
				return result, nil
			}
		}
	}
	return resizeGo(ctx, data, orientation, options, outputJPEG)
}

// resizeGo is the always-available pure-Go path.
func resizeGo(ctx context.Context, data []byte, orientation int, options Options, outputJPEG bool) (*Result, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	if goWorkingSet(config, format, options) > goMemoryBudget {
		return nil, ErrTooLarge
	}
	select {
	case goSlots <- struct{}{}:
		defer func() { <-goSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	source, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	scaled := fit(source, orientation, options.MaxWidth, options.MaxHeight, outputJPEG)
	oriented := Orient(scaled, orientation)
	encoded, mime, err := encodeGo(oriented, options.Quality, outputJPEG)
	if err != nil {
		return nil, err
	}
	bounds := oriented.Bounds()
	return &Result{Data: encoded, Width: bounds.Dx(), Height: bounds.Dy(), Mime: mime, Decoder: "go"}, nil
}

// cropGo orients the whole image, crops, then fits or fills. Crops are
// for previews and faces, so the source is usually small.
func cropGo(ctx context.Context, data []byte, orientation int, options Options, outputJPEG bool) (*Result, error) {
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	if goWorkingSet(config, format, options)+int64(config.Width)*int64(config.Height)*4 > goMemoryBudget {
		return nil, ErrTooLarge
	}
	select {
	case goSlots <- struct{}{}:
		defer func() { <-goSlots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	source, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupported, err)
	}
	full := Orient(fit(source, 1, 0, 0, outputJPEG), orientation)
	region := full.Bounds()
	if options.Crop != nil {
		region = options.Crop.Add(full.Bounds().Min).Intersect(full.Bounds())
		if region.Empty() {
			return nil, fmt.Errorf("%w: crop is outside the image", ErrInvalid)
		}
	}
	width, height := FitWithin(region.Dx(), region.Dy(), options.MaxWidth, options.MaxHeight)
	if options.Fill {
		// Cover: the largest centered window of the target's aspect ratio.
		width, height = min(options.MaxWidth, region.Dx()), min(options.MaxHeight, region.Dy())
		if region.Dx()*height > region.Dy()*width {
			cut := region.Dy() * width / height
			region.Min.X += (region.Dx() - cut) / 2
			region.Max.X = region.Min.X + cut
		} else {
			cut := region.Dx() * height / width
			region.Min.Y += (region.Dy() - cut) / 2
			region.Max.Y = region.Min.Y + cut
		}
		if region.Dx() < width || region.Dy() < height {
			width, height = FitWithin(width, height, region.Dx(), region.Dy())
		}
	}
	target := image.NewNRGBA(image.Rect(0, 0, width, height))
	if width == region.Dx() && height == region.Dy() {
		draw.Draw(target, target.Bounds(), full, region.Min, draw.Src)
	} else {
		draw.CatmullRom.Scale(target, target.Bounds(), full, region, draw.Src, nil)
	}
	encoded, mime, err := encodeGo(target, options.Quality, outputJPEG)
	if err != nil {
		return nil, err
	}
	return &Result{Data: encoded, Width: width, Height: height, Mime: mime, Decoder: "go"}, nil
}

// goWorkingSet estimates the pure-Go path's memory: the decoded source (8
// bytes per pixel for PNG, which may be 16-bit; 4 otherwise) plus the
// scaled and oriented copies.
func goWorkingSet(config image.Config, format string, options Options) int64 {
	perPixel := int64(4)
	if format == "png" {
		perPixel = 8
	}
	width, height := FitWithin(config.Width, config.Height, max(options.MaxWidth, options.MaxHeight), max(options.MaxWidth, options.MaxHeight))
	return int64(config.Width)*int64(config.Height)*perPixel + int64(width)*int64(height)*4*2
}

func encodeGo(img image.Image, quality int, outputJPEG bool) ([]byte, string, error) {
	var out bytes.Buffer
	if outputJPEG {
		if err := jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil, "", err
		}
		return out.Bytes(), "image/jpeg", nil
	}
	if err := png.Encode(&out, img); err != nil {
		return nil, "", err
	}
	return out.Bytes(), "image/png", nil
}

func swapsAxes(orientation int) bool { return orientation >= 5 && orientation <= 8 }

// FitWithin scales width x height down (never up) to fit the bounds; a
// zero bound is unbounded.
func FitWithin(width, height, maxWidth, maxHeight int) (int, int) {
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

// fit scales src (still in stored orientation) so that, once oriented, it
// fits maxWidth x maxHeight. Scaling before rotating keeps the transform
// cheap. For JPEG output, transparency is composited over white.
func fit(src image.Image, orientation, maxWidth, maxHeight int, opaque bool) *image.NRGBA {
	if swapsAxes(orientation) {
		maxWidth, maxHeight = maxHeight, maxWidth
	}
	bounds := src.Bounds()
	width, height := FitWithin(bounds.Dx(), bounds.Dy(), maxWidth, maxHeight)
	target := image.NewNRGBA(image.Rect(0, 0, width, height))
	op := draw.Src
	if opaque {
		draw.Draw(target, target.Bounds(), image.White, image.Point{}, draw.Src)
		op = draw.Over
	}
	if width == bounds.Dx() && height == bounds.Dy() {
		draw.Draw(target, target.Bounds(), src, bounds.Min, op)
	} else {
		draw.CatmullRom.Scale(target, target.Bounds(), src, bounds, op, nil)
	}
	return target
}
