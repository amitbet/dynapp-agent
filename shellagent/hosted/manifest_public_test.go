package hosted

import (
	"encoding/json"
	"strings"
	"testing"
)

func publicBlock(t *testing.T, mutate func(map[string]any)) map[string]any {
	t.Helper()
	var block map[string]any
	if err := json.Unmarshal([]byte(`{
		"entry": "server.wasm", "runtime": "wasm",
		"provides": [{"api": "acme/media", "v": 1}],
		"http": {"port": 8096, "websocket": ["/socket", "/live/*"], "lan": true},
		"assets": [{"archive": "web.zip", "mount": "/web/", "spa": true}],
		"permissions": [
			{"permission": "server.http", "reason": "Lets players on your network sign in with their own accounts."},
			{"permission": "server.files", "reason": "Reads the media folders you choose; never writes.", "configKey": "mediaFolders"},
			{"permission": "server.media", "reason": "Reads media details and makes thumbnails with ffmpeg.", "transcode": true}
		],
		"config": [{"key": "mediaFolders", "type": "paths", "default": [], "label": "Media folders"}],
		"requires": ["http.public", "fs.read", "media.tools", "media.transcode", "body.stream", "ws"]
	}`), &block); err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(block)
	}
	return block
}

func TestParsePublicSpec(t *testing.T) {
	spec, err := ParseSpec(publicBlock(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if spec.HTTP == nil || spec.HTTP.Port != 8096 || !spec.HTTP.LAN || len(spec.HTTP.WebSocket) != 2 {
		t.Fatalf("http = %+v", spec.HTTP)
	}
	if len(spec.Assets) != 1 || spec.Assets[0].Index != "index.html" || !spec.Assets[0].SPA || spec.Assets[0].Mount != "/web/" {
		t.Fatalf("assets = %+v", spec.Assets)
	}
	if spec.FilesConfigKey() != "mediaFolders" || !spec.MediaTranscode() {
		t.Fatal("files/media permissions not parsed")
	}
	for path, want := range map[string]bool{"/socket": true, "/socket/x": false, "/live/a/b": true, "/live": false, "/other": false} {
		if got := spec.webSocketPath(path, true); got != want {
			t.Errorf("webSocketPath(%q) = %v", path, got)
		}
	}
}

func TestParsePublicSpecRejects(t *testing.T) {
	cases := map[string]func(map[string]any){
		"http without permission": func(b map[string]any) {
			b["permissions"] = b["permissions"].([]any)[1:]
		},
		"permission without http": func(b map[string]any) { delete(b, "http") },
		"low port":                func(b map[string]any) { b["http"].(map[string]any)["port"] = 80 },
		"traversal ws path":       func(b map[string]any) { b["http"].(map[string]any)["websocket"] = []any{"/a/../b"} },
		"reserved ws path":        func(b map[string]any) { b["http"].(map[string]any)["websocket"] = []any{"/health"} },
		"wildcard in middle":      func(b map[string]any) { b["http"].(map[string]any)["websocket"] = []any{"/a/*/b"} },
		"too many ws paths": func(b map[string]any) {
			b["http"].(map[string]any)["websocket"] = []any{"/a", "/b", "/c", "/d", "/e", "/f", "/g", "/h", "/i"}
		},
		"lan not bool":         func(b map[string]any) { b["http"].(map[string]any)["lan"] = "yes" },
		"asset not zip":        func(b map[string]any) { b["assets"] = []any{map[string]any{"archive": "web.tar", "mount": "/web/"}} },
		"asset traversal":      func(b map[string]any) { b["assets"] = []any{map[string]any{"archive": "../web.zip", "mount": "/web/"}} },
		"asset mount no slash": func(b map[string]any) { b["assets"] = []any{map[string]any{"archive": "web.zip", "mount": "/web"}} },
		"asset mount reserved": func(b map[string]any) {
			b["assets"] = []any{map[string]any{"archive": "web.zip", "mount": "/.well-known/x/"}}
		},
		"asset twice": func(b map[string]any) {
			b["assets"] = []any{map[string]any{"archive": "web.zip", "mount": "/a/"}, map[string]any{"archive": "web.zip", "mount": "/b/"}}
		},
		"too many assets": func(b map[string]any) {
			var list []any
			for _, name := range []string{"a", "b", "c", "d", "e"} {
				list = append(list, map[string]any{"archive": name + ".zip", "mount": "/" + name + "/"})
			}
			b["assets"] = list
		},
		"files without configKey": func(b map[string]any) {
			delete(b["permissions"].([]any)[1].(map[string]any), "configKey")
		},
		"configKey not paths": func(b map[string]any) {
			b["config"] = []any{map[string]any{"key": "mediaFolders", "type": "string", "label": "x"}}
		},
		"configKey missing": func(b map[string]any) { b["config"] = []any{} },
		"media without files": func(b map[string]any) {
			list := b["permissions"].([]any)
			b["permissions"] = []any{list[0], list[2]}
			b["config"] = []any{}
		},
		"transcode on other permission": func(b map[string]any) {
			b["permissions"].([]any)[0].(map[string]any)["transcode"] = true
		},
		"configKey on other permission": func(b map[string]any) {
			b["permissions"].([]any)[0].(map[string]any)["configKey"] = "mediaFolders"
		},
		"relative default path": func(b map[string]any) {
			b["config"] = []any{map[string]any{"key": "mediaFolders", "type": "paths", "default": []any{"media"}, "label": "x"}}
		},
	}
	for name, mutate := range cases {
		if _, err := ParseSpec(publicBlock(t, mutate)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestNormalizePaths(t *testing.T) {
	got, err := normalizePaths([]any{"/media/movies/", "/media/movies", "/media/../srv/tv", `c:\Media\Films\`, `D:\`})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/media/movies", "/srv/tv", `C:\Media\Films`, `D:\`}
	if strings.Join(got.([]string), "|") != strings.Join(want, "|") {
		t.Fatalf("got %q", got)
	}
	for _, bad := range []any{"x", []any{1}, []any{"relative/path"}, []any{""}, []any{"/a\x00b"}} {
		if _, err := normalizePaths(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	field := ConfigField{Key: "dirs", Type: "paths"}
	if value := effectiveConfig([]ConfigField{field}, map[string]any{})["dirs"]; len(value.([]string)) != 0 {
		t.Fatalf("default = %v", value)
	}
}

func TestCoversPublicChanges(t *testing.T) {
	base, err := ParseSpec(publicBlock(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	same, _ := ParseSpec(publicBlock(t, nil))
	if !base.covers(same) {
		t.Fatal("an identical manifest must update automatically")
	}
	changes := map[string]func(map[string]any){
		"new asset": func(b map[string]any) {
			b["assets"] = append(b["assets"].([]any), map[string]any{"archive": "more.zip", "mount": "/more/"})
		},
		"new ws path": func(b map[string]any) {
			b["http"].(map[string]any)["websocket"] = []any{"/socket", "/live/*", "/new"}
		},
		"new config key": func(b map[string]any) {
			b["config"] = []any{map[string]any{"key": "folders", "type": "paths", "label": "x"}}
			b["permissions"].([]any)[1].(map[string]any)["configKey"] = "folders"
		},
	}
	for name, mutate := range changes {
		next, err := ParseSpec(publicBlock(t, mutate))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if base.covers(next) {
			t.Errorf("%s: should pause automatic updates", name)
		}
	}
	// Turning LAN on or transcode on needs review; turning them off does not.
	noLAN, _ := ParseSpec(publicBlock(t, func(b map[string]any) { b["http"].(map[string]any)["lan"] = false }))
	noTranscode, _ := ParseSpec(publicBlock(t, func(b map[string]any) { b["permissions"].([]any)[2].(map[string]any)["transcode"] = false }))
	if !base.covers(noLAN) || noLAN.covers(base) {
		t.Error("LAN exposure change misclassified")
	}
	if !base.covers(noTranscode) || noTranscode.covers(base) {
		t.Error("transcode change misclassified")
	}
	noPublic, _ := ParseSpec(publicBlock(t, func(b map[string]any) {
		delete(b, "http")
		b["permissions"] = b["permissions"].([]any)[1:]
	}))
	if noPublic.covers(base) {
		t.Error("adding server.http must pause automatic updates")
	}
}

func TestParseLANConfigKey(t *testing.T) {
	withKey := func(config map[string]any, mutate func(http map[string]any)) map[string]any {
		return publicBlock(t, func(b map[string]any) {
			if config != nil {
				b["config"] = append(b["config"].([]any), config)
			}
			http := b["http"].(map[string]any)
			http["lanConfigKey"] = "shareOnLan"
			if mutate != nil {
				mutate(http)
			}
		})
	}
	field := func(extra map[string]any) map[string]any {
		f := map[string]any{"key": "shareOnLan", "type": "boolean", "label": "Share on the local network"}
		for k, v := range extra {
			f[k] = v
		}
		return f
	}
	spec, err := ParseSpec(withKey(field(map[string]any{"default": false}), nil))
	if err != nil || spec.HTTP.LANConfigKey != "shareOnLan" {
		t.Fatalf("%+v %v", spec, err)
	}
	if spec.PublicLAN(map[string]any{}) || spec.PublicLAN(map[string]any{"shareOnLan": false}) || !spec.PublicLAN(map[string]any{"shareOnLan": true}) {
		t.Fatal("PublicLAN does not follow the owner's switch")
	}
	for name, block := range map[string]map[string]any{
		"missing entry":    withKey(nil, nil),
		"not boolean":      withKey(map[string]any{"key": "shareOnLan", "type": "string", "label": "x"}, nil),
		"defaults to true": withKey(field(map[string]any{"default": true}), nil),
		"without lan":      withKey(field(nil), func(h map[string]any) { h["lan"] = false }),
		"not a string":     withKey(field(nil), func(h map[string]any) { h["lanConfigKey"] = true }),
		"empty":            withKey(field(nil), func(h map[string]any) { h["lanConfigKey"] = "" }),
	} {
		if _, err := ParseSpec(block); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// lan: true without a key still exposes the listener as before.
	plain, _ := ParseSpec(publicBlock(t, nil))
	if !plain.PublicLAN(nil) {
		t.Fatal("plain lan: true")
	}
	// Adding the switch needs no review; dropping it does.
	if !plain.covers(spec) || spec.covers(plain) {
		t.Fatal("lanConfigKey change misclassified")
	}
}
