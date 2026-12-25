package imaging

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"runtime"
	"testing"
)

func gradient(width, height int, alpha uint8) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetNRGBA(x, y, color.NRGBA{uint8(x * 255 / max(1, width-1)), uint8(y * 255 / max(1, height-1)), 90, alpha})
		}
	}
	return img
}

func encodeJPEG(t testing.TB, img image.Image, orientation int) []byte {
	t.Helper()
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	data := buffer.Bytes()
	if orientation <= 1 {
		return data
	}
	// SOI, then an APP1 Exif segment with IFD0 Orientation, then the rest.
	tiff := []byte("MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x00\x00\x00\x00\x00\x00\x00")
	binary.BigEndian.PutUint16(tiff[18:], uint16(orientation))
	payload := append([]byte("Exif\x00\x00"), tiff...)
	segment := []byte{0xFF, 0xE1, 0, 0}
	binary.BigEndian.PutUint16(segment[2:], uint16(len(payload)+2))
	out := append([]byte{0xFF, 0xD8}, segment...)
	out = append(out, payload...)
	return append(out, data[2:]...)
}

func TestOrient(t *testing.T) {
	// 3x2 image; pixel value encodes its source position.
	src := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 3; x++ {
			src.SetNRGBA(x, y, color.NRGBA{uint8(x), uint8(y), 0, 255})
		}
	}
	// For each orientation, where the source's top-left (0,0) and top-right
	// (2,0) pixels end up.
	cases := map[int][4]int{
		1: {0, 0, 2, 0}, 2: {2, 0, 0, 0}, 3: {2, 1, 0, 1}, 4: {0, 1, 2, 1},
		5: {0, 0, 0, 2}, 6: {1, 0, 1, 2}, 7: {1, 2, 1, 0}, 8: {0, 2, 0, 0},
	}
	for orientation, want := range cases {
		out := Orient(src, orientation)
		if swapsAxes(orientation) != (out.Bounds().Dx() == 2) {
			t.Fatalf("%d: size %v", orientation, out.Bounds())
		}
		tl, tr := out.NRGBAAt(want[0], want[1]), out.NRGBAAt(want[2], want[3])
		if tl.R != 0 || tl.G != 0 || tr.R != 2 || tr.G != 0 {
			t.Errorf("orientation %d: %v %v", orientation, tl, tr)
		}
	}
}

func TestJPEGOrientation(t *testing.T) {
	for _, orientation := range []int{1, 3, 6, 8} {
		data := encodeJPEG(t, gradient(8, 4, 255), orientation)
		if got := JPEGOrientation(data); got != orientation {
			t.Errorf("orientation %d read as %d", orientation, got)
		}
	}
	for _, junk := range [][]byte{nil, {0xFF}, {0xFF, 0xD8, 0xFF, 0xE1, 0xFF, 0xFF}, []byte("not a jpeg")} {
		if JPEGOrientation(junk) != 1 {
			t.Errorf("%q", junk)
		}
	}
}

func TestResizeGo(t *testing.T) {
	ctx := context.Background()
	var transparent bytes.Buffer
	_ = png.Encode(&transparent, gradient(400, 200, 0))
	result, err := Resize(ctx, transparent.Bytes(), Options{MaxWidth: 100, Format: "jpeg"})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(result.Data))
	if err != nil || result.Width != 100 || result.Height != 50 || result.Mime != "image/jpeg" {
		t.Fatalf("%+v %v", result, err)
	}
	if r, g, b, _ := decoded.At(50, 25).RGBA(); r>>8 < 240 || g>>8 < 240 || b>>8 < 240 {
		t.Errorf("transparent pixels must become white, got %d %d %d", r>>8, g>>8, b>>8)
	}
	pngResult, err := Resize(ctx, transparent.Bytes(), Options{MaxHeight: 20, Format: "png"})
	if err != nil || pngResult.Mime != "image/png" || pngResult.Width != 40 {
		t.Fatalf("png %+v %v", pngResult, err)
	}
	webp, err := Resize(ctx, transparent.Bytes(), Options{MaxWidth: 10, Format: "webp"})
	if err != nil || webp.Mime != "image/jpeg" {
		t.Fatalf("webp falls back to jpeg: %+v %v", webp, err)
	}
	rotated := encodeJPEG(t, gradient(200, 100, 255), 6)
	if w, h, mime, err := Info(rotated); err != nil || w != 100 || h != 200 || mime != "image/jpeg" {
		t.Fatalf("info %d %d %s %v", w, h, mime, err)
	}
	upright, err := resizeGo(ctx, rotated, 6, Options{MaxWidth: 50, MaxHeight: 50, Quality: 80, MaxPixels: DefaultMaxPixels}, true)
	if err != nil || upright.Width != 25 || upright.Height != 50 {
		t.Fatalf("oriented %+v %v", upright, err)
	}
	if _, err := Resize(ctx, rotated, Options{MaxPixels: 1000}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("pixel limit: %v", err)
	}
	if _, err := Resize(ctx, []byte("nope"), Options{}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("garbage: %v", err)
	}
	if _, err := Resize(ctx, rotated, Options{Quality: 101}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("quality: %v", err)
	}
	if same, err := Resize(ctx, transparent.Bytes(), Options{MaxWidth: 1000}); err != nil || same.Width != 400 {
		t.Fatalf("no upscaling: %+v %v", same, err)
	}
}

// testTurboJPEG loads a libturbojpeg for tests from DYNAPP_TURBOJPEG or a
// Homebrew install. Production code only loads the copy beside the agent.
func testTurboJPEG(t testing.TB) *turboJPEG {
	t.Helper()
	// CI points DYNAPP_TURBOJPEG at the library the release ships: it must
	// load, not skip.
	if path := os.Getenv("DYNAPP_TURBOJPEG"); path != "" {
		lib, err := loadTurboJPEG(path)
		if err != nil || lib == nil {
			t.Fatalf("DYNAPP_TURBOJPEG=%s does not load: %v", path, err)
		}
		return lib
	}
	candidates := []string{}
	if runtime.GOOS == "darwin" {
		candidates = append(candidates, "/opt/homebrew/opt/jpeg-turbo/lib/libturbojpeg.dylib", "/usr/local/opt/jpeg-turbo/lib/libturbojpeg.dylib")
	}
	if runtime.GOOS == "linux" {
		candidates = append(candidates, "/usr/lib/x86_64-linux-gnu/libturbojpeg.so.0", "/usr/lib/aarch64-linux-gnu/libturbojpeg.so.0")
	}
	for _, path := range candidates {
		if path == "" {
			continue
		}
		if lib, err := loadTurboJPEG(path); err == nil && lib != nil {
			return lib
		}
	}
	t.Skip("libturbojpeg is not installed")
	return nil
}

func TestTurboJPEG(t *testing.T) {
	lib := testTurboJPEG(t)
	ctx := context.Background()
	source := gradient(1600, 1200, 255)
	data := encodeJPEG(t, source, 6)
	options := Options{MaxWidth: 480, MaxHeight: 360, Quality: 80, MaxPixels: DefaultMaxPixels}
	fast, err := lib.resize(ctx, data, 6, options, true)
	if err != nil {
		t.Fatal(err)
	}
	slow, err := resizeGo(ctx, data, 6, options, true)
	if err != nil {
		t.Fatal(err)
	}
	if fast.Width != slow.Width || fast.Height != slow.Height || fast.Width != 270 || fast.Height != 360 || fast.Decoder != "turbojpeg" {
		t.Fatalf("turbo %dx%d, go %dx%d", fast.Width, fast.Height, slow.Width, slow.Height)
	}
	a, _ := jpeg.Decode(bytes.NewReader(fast.Data))
	b, _ := jpeg.Decode(bytes.NewReader(slow.Data))
	var diff, count float64
	for y := 0; y < fast.Height; y += 7 {
		for x := 0; x < fast.Width; x += 7 {
			r1, g1, b1, _ := a.At(x, y).RGBA()
			r2, g2, b2, _ := b.At(x, y).RGBA()
			diff += abs(int(r1>>8)-int(r2>>8)) + abs(int(g1>>8)-int(g2>>8)) + abs(int(b1>>8)-int(b2>>8))
			count += 3
		}
	}
	if mean := diff / count; mean > 6 {
		t.Fatalf("turbo and Go outputs differ by %.1f on average", mean)
	}
	pngOut, err := lib.resize(ctx, data, 1, Options{MaxWidth: 100, Quality: 80, MaxPixels: DefaultMaxPixels}, false)
	if err != nil || pngOut.Mime != "image/png" || pngOut.Width != 100 {
		t.Fatalf("png %+v %v", pngOut, err)
	}
	// Limits and bad data fall back (an error here; Resize then uses Go).
	if _, err := lib.resize(ctx, data, 1, Options{MaxWidth: 100, Quality: 80, MaxPixels: 1000}, true); err == nil {
		t.Fatal("the pixel limit was ignored")
	}
	if _, err := lib.resize(ctx, append([]byte{0xFF, 0xD8, 0xFF}, make([]byte, 64)...), 1, options, true); err == nil {
		t.Fatal("garbage decoded")
	}
	truncated := data[:len(data)/2]
	if _, err := lib.resize(ctx, truncated, 1, options, true); err == nil {
		t.Fatal("a truncated JPEG must fall back to Go")
	}
}

func abs(v int) float64 {
	if v < 0 {
		return float64(-v)
	}
	return float64(v)
}

func benchmarkPhoto(b *testing.B) []byte {
	return encodeJPEG(b, gradient(4000, 3000, 255), 1)
}

// BenchmarkResizeGo and BenchmarkResizeTurboJPEG compare the two paths for a
// 12 MP JPEG to a 480x360 thumbnail.
func BenchmarkResizeGo(b *testing.B) {
	data := benchmarkPhoto(b)
	options := Options{MaxWidth: 480, MaxHeight: 360, Quality: 72, MaxPixels: DefaultMaxPixels}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := resizeGo(context.Background(), data, 1, options, true); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResizeTurboJPEG(b *testing.B) {
	lib := testTurboJPEG(b)
	data := benchmarkPhoto(b)
	options := Options{MaxWidth: 480, MaxHeight: 360, Quality: 72, MaxPixels: DefaultMaxPixels}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := lib.resize(context.Background(), data, 1, options, true); err != nil {
			b.Fatal(err)
		}
	}
}

// pngHeader is a valid PNG signature and IHDR for width x height; enough
// for DecodeConfig, nothing to decode.
func pngHeader(width, height uint32) []byte {
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], width)
	binary.BigEndian.PutUint32(ihdr[4:], height)
	ihdr[8], ihdr[9] = 16, 6 // 16-bit RGBA
	chunk := append([]byte("IHDR"), ihdr...)
	out := append([]byte("\x89PNG\r\n\x1a\n"), 0, 0, 0, 13)
	out = append(out, chunk...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(chunk))
}

func TestGoMemoryBudget(t *testing.T) {
	header := pngHeader(12000, 9000)
	if w, h, _, err := Info(header); err != nil || w != 12000 || h != 9000 {
		t.Fatalf("info %d %d %v", w, h, err)
	}
	// 108 MP of 16-bit pixels is over the working-set budget even when
	// the caller allows that many pixels; it is refused before decoding.
	if _, err := Resize(context.Background(), header, Options{MaxWidth: 100, MaxPixels: 200_000_000}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("over budget: %v", err)
	}
}

func TestResizeCropAndFill(t *testing.T) {
	// 200x100: left half red, right half blue.
	src := image.NewNRGBA(image.Rect(0, 0, 200, 100))
	for y := 0; y < 100; y++ {
		for x := 0; x < 200; x++ {
			c := color.NRGBA{255, 0, 0, 255}
			if x >= 100 {
				c = color.NRGBA{0, 0, 255, 255}
			}
			src.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, src)
	decode := func(r *Result) image.Image {
		img, _, err := image.Decode(bytes.NewReader(r.Data))
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	// Crop the blue half and fill 40x40.
	r, err := Resize(context.Background(), buf.Bytes(), Options{Crop: &image.Rectangle{Min: image.Pt(120, 10), Max: image.Pt(190, 90)}, MaxWidth: 40, MaxHeight: 40, Fill: true, Format: "png"})
	if err != nil || r.Width != 40 || r.Height != 40 {
		t.Fatalf("crop+fill: %v %+v", err, r)
	}
	if _, _, b, _ := decode(r).At(20, 20).RGBA(); b < 0xf000 {
		t.Fatalf("crop+fill is not blue")
	}
	// Fill alone keeps the center: 200x100 to 50x50 covers x 50..150.
	r, err = Resize(context.Background(), buf.Bytes(), Options{MaxWidth: 50, MaxHeight: 50, Fill: true, Format: "png"})
	if err != nil || r.Width != 50 || r.Height != 50 {
		t.Fatalf("fill: %v %+v", err, r)
	}
	img := decode(r)
	if red, _, _, _ := img.At(5, 25).RGBA(); red < 0xf000 {
		t.Fatal("left of the center should be red")
	}
	if _, _, b, _ := img.At(45, 25).RGBA(); b < 0xf000 {
		t.Fatal("right of the center should be blue")
	}
	// Crop clipped to the image; fully outside is invalid.
	if r, err = Resize(context.Background(), buf.Bytes(), Options{Crop: &image.Rectangle{Min: image.Pt(150, 50), Max: image.Pt(400, 400)}, Format: "png"}); err != nil || r.Width != 50 || r.Height != 50 {
		t.Fatalf("clipped crop: %v %+v", err, r)
	}
	if _, err = Resize(context.Background(), buf.Bytes(), Options{Crop: &image.Rectangle{Min: image.Pt(300, 0), Max: image.Pt(400, 10)}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("outside crop: %v", err)
	}
	if _, err = Resize(context.Background(), buf.Bytes(), Options{Fill: true, MaxWidth: 10}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("fill without height: %v", err)
	}
}
