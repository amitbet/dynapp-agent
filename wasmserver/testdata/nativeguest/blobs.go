package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"strings"
	"time"

	"github.com/amitbet/dynapp-agent/wasmserver"
)

// checkBlobs compares the SDK's binary blob and image calls with the JSON
// form of the same ops.
func checkBlobs() error {
	big := make([]byte, 5<<20+3)
	for i := range big {
		big[i] = byte(i * i >> 7)
	}
	for key, data := range map[string][]byte{"empty": {}, "zero": {0}, "json": []byte(`{"result":1}`), "big": big} {
		info, err := wasmserver.Blobs.Put(key, data, "x/"+key)
		if err != nil || info.Key != key || info.Size != int64(len(data)) {
			return fmt.Errorf("put %s: %v %v", key, info, err)
		}
		blob, err := wasmserver.Blobs.Get(key)
		if err != nil || blob == nil || !bytes.Equal(blob.Data, data) || blob.Mime != "x/"+key || blob.Size != int64(len(data)) {
			return fmt.Errorf("get %s: %v", key, err)
		}
		encoded, err := wasmserver.Blobs.GetBase64(key)
		if err != nil || *encoded != base64.StdEncoding.EncodeToString(data) {
			return fmt.Errorf("get %s as base64: %v", key, err)
		}
	}
	part, size, err := wasmserver.Blobs.Read("big", 1<<20, 1<<20)
	if err != nil || size != int64(len(big)) || !bytes.Equal(part, big[1<<20:2<<20]) {
		return fmt.Errorf("read: %d %v", size, err)
	}
	if blob, err := wasmserver.Blobs.Get("missing"); blob != nil || err != nil {
		return fmt.Errorf("a missing blob gave %v, %v", blob, err)
	}
	var failed *wasmserver.Error
	if _, err := wasmserver.Blobs.Put("../bad", nil, ""); !errors.As(err, &failed) || failed.Code != "InvalidArgument" {
		return fmt.Errorf("a bad key gave %v", err)
	}
	if _, err := wasmserver.Blobs.Put("full", make([]byte, 6<<20), ""); !errors.As(err, &failed) || failed.Code != "QuotaExceeded" {
		return fmt.Errorf("a full store gave %v", err)
	}
	for _, args := range []string{"\x00", "\x00\xff\xff\xff\xff{}", "\x00\x02\x00\x00\x00{", "\x00\x01\x00\x00\x00{"} {
		if _, err := wasmserver.CallRaw("blobs.put", []byte(args)); !errors.As(err, &failed) || failed.Code != "InvalidArgument" {
			return fmt.Errorf("arguments %q gave %v", args, err)
		}
	}

	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewNRGBA(image.Rect(0, 0, 64, 32))); err != nil {
		return err
	}
	if _, err := wasmserver.Blobs.Put("picture", picture.Bytes(), "image/png"); err != nil {
		return err
	}
	source := wasmserver.ImageSource{Blob: "picture"}
	small, err := wasmserver.Image.Resize(source, 16, 0, 0, "png")
	if err != nil || small.Width != 16 || small.Height != 8 || small.Mime != "image/png" {
		return fmt.Errorf("resize: %v %v", small, err)
	}
	var plain struct{ Base64 string }
	if err := wasmserver.Call("image.resize", map[string]any{"source": source, "maxWidth": 16, "format": "png"}, &plain); err != nil {
		return err
	}
	if plain.Base64 != base64.StdEncoding.EncodeToString(small.Data) {
		return errors.New("resize: the two forms differ")
	}
	return nil
}

// timeBlobs times a 5 MiB blob in both forms.
func timeBlobs() string {
	var out strings.Builder
	data := make([]byte, 5<<20)
	timed := func(name string, f func() error) {
		start := time.Now()
		if err := f(); err != nil {
			fmt.Fprint(&out, err)
		}
		fmt.Fprintf(&out, "%s %v\n", name, time.Since(start).Round(10*time.Microsecond))
	}
	timed("put, base64", func() error {
		return wasmserver.Call("blobs.put", map[string]string{"key": "big", "base64": base64.StdEncoding.EncodeToString(data)}, nil)
	})
	timed("put", func() error { _, err := wasmserver.Blobs.Put("big", data, ""); return err })
	timed("get, base64", func() error {
		var stored struct{ Base64 string }
		if err := wasmserver.Call("blobs.get", map[string]string{"key": "big"}, &stored); err != nil {
			return err
		}
		_, err := base64.StdEncoding.DecodeString(stored.Base64)
		return err
	})
	timed("get", func() error { _, err := wasmserver.Blobs.Get("big"); return err })
	return out.String()
}
