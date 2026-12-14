package hosted

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const reason = "A reason that is long enough for validation."

func validBlock() map[string]any {
	var block map[string]any
	_ = json.Unmarshal([]byte(`{
	  "entry": "server.js",
	  "provides": [{"api": "amit-bet/notes", "v": 1}],
	  "apps": ["amit-bet/notes"],
	  "permissions": [
	    {"permission": "server.store", "reason": "Keeps your notes in a private database on this machine."},
	    {"permission": "server.blobs", "reason": "Stores photos and voice recordings attached to notes.", "quotaMB": 4096},
	    {"permission": "server.secrets", "reason": "Finds passwords and keys in notes so the AI agent never sees them."},
	    {"permission": "server.agent", "reason": "Lets Codex or Claude search your notes through read-only tools.", "providers": ["claude", "codex"]},
	    {"permission": "server.net", "reason": "Fetches link previews from a known service.", "connect": ["https://api.example.com/v1/"]}
	  ],
	  "config": [
	    {"key": "agentProvider", "type": "enum", "values": ["claude", "codex"], "default": "claude", "label": "AI agent"},
	    {"key": "secretModel", "type": "string", "default": "", "label": "Ollama model"},
	    {"key": "limit", "type": "number", "default": 10, "label": "Limit"},
	    {"key": "verbose", "type": "boolean", "default": false, "label": "Verbose"},
	    {"key": "apiKey", "type": "secret", "label": "API key"}
	  ]
	}`), &block)
	return block
}

func TestParseSpecValid(t *testing.T) {
	spec, err := ParseSpec(validBlock())
	if err != nil {
		t.Fatal(err)
	}
	if spec.Entry != "server.js" || len(spec.Provides) != 1 || spec.Provides[0] != (API{"amit-bet/notes", 1}) || len(spec.Permissions) != 5 || len(spec.Config) != 5 {
		t.Fatalf("%+v", spec)
	}
	if spec.BlobQuotaBytes() != 4096<<20 || len(spec.AgentProviders()) != 2 || len(spec.NetPatterns()) != 1 || !spec.Has(PermSecrets) {
		t.Fatalf("%+v", spec)
	}
	if spec.Config[2].Default != float64(10) || spec.Config[3].Default != false {
		t.Fatalf("defaults %+v", spec.Config)
	}
	raw, _ := json.Marshal(validBlock())
	if _, err := ParseSpec(json.RawMessage(raw)); err != nil {
		t.Fatal(err)
	}
	minimal, err := ParseSpec(map[string]any{"entry": "lib/main.js", "provides": []any{map[string]any{"api": "a/b", "v": 2.0}},
		"permissions": []any{map[string]any{"permission": "server.blobs", "reason": reason}}})
	if err != nil || minimal.BlobQuotaBytes() != 1024<<20 || minimal.Entry != "lib/main.js" || minimal.Runtime != RuntimeJS {
		t.Fatalf("%+v %v", minimal, err)
	}
	wasm, err := ParseSpec(map[string]any{"runtime": "wasm", "entry": "bin/server.wasm", "provides": []any{map[string]any{"api": "a/b", "v": 1.0}}})
	if err != nil || wasm.Runtime != RuntimeWasm || wasm.Entry != "bin/server.wasm" {
		t.Fatalf("%+v %v", wasm, err)
	}
	explicitJS, err := ParseSpec(map[string]any{"runtime": "js", "entry": "server.js", "provides": []any{map[string]any{"api": "a/b", "v": 1.0}}})
	if err != nil || explicitJS.Runtime != RuntimeJS {
		t.Fatalf("%+v %v", explicitJS, err)
	}
}

func TestParseSpecRejects(t *testing.T) {
	set := func(key string, value any) func(map[string]any) {
		return func(block map[string]any) { block[key] = value }
	}
	permission := func(index int, key string, value any) func(map[string]any) {
		return func(block map[string]any) {
			block["permissions"].([]any)[index].(map[string]any)[key] = value
		}
	}
	config := func(index int, key string, value any) func(map[string]any) {
		return func(block map[string]any) {
			block["config"].([]any)[index].(map[string]any)[key] = value
		}
	}
	manyAPIs := []any{}
	for i := 0; i < 9; i++ {
		manyAPIs = append(manyAPIs, map[string]any{"api": fmt.Sprintf("a/b%d", i), "v": 1.0})
	}
	manyConfig := []any{}
	for i := 0; i < 33; i++ {
		manyConfig = append(manyConfig, map[string]any{"key": fmt.Sprintf("k%d", i), "type": "string", "label": "L"})
	}
	cases := map[string]func(map[string]any){
		"missing entry":       set("entry", ""),
		"absolute entry":      set("entry", "/server.js"),
		"parent entry":        set("entry", "../server.js"),
		"backslash entry":     set("entry", `lib\server.js`),
		"not js":              set("entry", "server.ts"),
		"dot segment":         set("entry", "./server.js"),
		"unknown runtime":     set("runtime", "python"),
		"wasm with js entry":  set("runtime", "wasm"),
		"js with wasm entry":  set("entry", "server.wasm"),
		"no provides":         set("provides", []any{}),
		"too many provides":   set("provides", manyAPIs),
		"bad api":             set("provides", []any{map[string]any{"api": "Bad/API", "v": 1.0}}),
		"api v0":              set("provides", []any{map[string]any{"api": "a/b", "v": 0.0}}),
		"api v fraction":      set("provides", []any{map[string]any{"api": "a/b", "v": 1.5}}),
		"duplicate api":       set("provides", []any{map[string]any{"api": "a/b", "v": 1.0}, map[string]any{"api": "a/b", "v": 2.0}}),
		"too many apps":       set("apps", []any{"a/a", "a/b", "a/c", "a/d", "a/e", "a/f", "a/g", "a/h", "a/i"}),
		"bad app":             set("apps", []any{"nope"}),
		"unknown permission":  permission(0, "permission", "server.fs"),
		"short reason":        permission(0, "reason", "too short"),
		"quota on store":      permission(0, "quotaMB", 5.0),
		"quota too big":       permission(1, "quotaMB", 70000.0),
		"quota zero":          permission(1, "quotaMB", 0.0),
		"no providers":        permission(3, "providers", []any{}),
		"bad provider":        permission(3, "providers", []any{"gemini"}),
		"providers elsewhere": permission(0, "providers", []any{"claude"}),
		"no connect":          permission(4, "connect", []any{}),
		"http connect":        permission(4, "connect", []any{"http://api.example.com/"}),
		"wildcard connect":    permission(4, "connect", []any{"https://*.example.com/"}),
		"duplicate perm": func(block map[string]any) {
			block["permissions"] = append(block["permissions"].([]any), map[string]any{"permission": "server.store", "reason": reason})
		},
		"too many config":     set("config", manyConfig),
		"bad key":             config(0, "key", "1abc"),
		"long key":            config(0, "key", "a"+strings.Repeat("b", 40)),
		"no label":            config(0, "label", ""),
		"unknown type":        config(0, "type", "date"),
		"enum without values": config(0, "values", []any{}),
		"enum bad default":    config(0, "default", "gemini"),
		"values on string":    config(1, "values", []any{"a"}),
		"number default":      config(2, "default", "ten"),
		"boolean default":     config(3, "default", "yes"),
		"duplicate key":       config(1, "key", "agentProvider"),
		"permissions object":  set("permissions", map[string]any{}),
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			block := validBlock()
			mutate(block)
			if _, err := ParseSpec(block); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
	if _, err := ParseSpec("nope"); err == nil {
		t.Fatal("non-object block")
	}
}

func TestParsePackage(t *testing.T) {
	pkg, err := ParsePackage(map[string]any{"id": "notes-server", "name": "Notes Server", "version": "0.1.0", "icon": "icon.svg", "server": validBlock()})
	if err != nil || pkg.Name != "Notes Server" || pkg.Version != "0.1.0" || pkg.Icon != "icon.svg" {
		t.Fatalf("%+v %v", pkg, err)
	}
	if _, err := ParsePackage(map[string]any{"name": "App"}); err == nil {
		t.Fatal("no server block")
	}
	if _, err := ParsePackage(map[string]any{"server": validBlock()}); err == nil {
		t.Fatal("no name")
	}
}

func TestConfigMergeAndView(t *testing.T) {
	spec, _ := ParseSpec(validBlock())
	stored, err := mergeConfig(spec.Config, map[string]any{"stale": "x"}, map[string]any{"agentProvider": "codex", "limit": 5.0, "apiKey": "abc", "verbose": true})
	if err != nil {
		t.Fatal(err)
	}
	if _, kept := stored["stale"]; kept {
		t.Fatal("keys the schema no longer has are dropped")
	}
	view := configView(spec.Config, stored)
	if view.Values["agentProvider"] != "codex" || view.Values["limit"] != 5.0 || view.Values["secretModel"] != "" || view.Values["verbose"] != true ||
		len(view.SecretsSet) != 1 || view.SecretsSet[0] != "apiKey" {
		t.Fatalf("%+v", view)
	}
	if _, ok := view.Values["apiKey"]; ok {
		t.Fatal("secrets are write-only")
	}
	effective := effectiveConfig(spec.Config, stored)
	if effective["apiKey"] != "abc" {
		t.Fatal("the server sees its own secrets")
	}
	reset, err := mergeConfig(spec.Config, stored, map[string]any{"apiKey": nil, "agentProvider": nil})
	if err != nil {
		t.Fatal(err)
	}
	if view := configView(spec.Config, reset); len(view.SecretsSet) != 0 || view.Values["agentProvider"] != "claude" {
		t.Fatalf("%+v", view)
	}
	for name, update := range map[string]map[string]any{
		"unknown":   {"nope": "x"},
		"enum":      {"agentProvider": "gemini"},
		"number":    {"limit": "5"},
		"boolean":   {"verbose": "true"},
		"secret":    {"apiKey": 5.0},
		"too large": {"secretModel": strings.Repeat("x", maxConfigValueLength+1)},
	} {
		if _, err := mergeConfig(spec.Config, stored, update); err == nil {
			t.Fatalf("%s must fail", name)
		}
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err := writeConfigFile(path, stored); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(path); os.PathSeparator == '/' && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode())
	}
	again, err := readConfigFile(path)
	if err != nil || again["apiKey"] != "abc" {
		t.Fatalf("%v %v", again, err)
	}
}

func TestServerLogRingAndRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "logs", "server.log")
	log := newServerLog(path)
	log.rotateAt = 4096
	for i := 0; i < logRingSize+50; i++ {
		log.Add("warning", fmt.Sprintf("line %d %s", i, strings.Repeat("x", 40)))
	}
	entries, next := log.Since(0, maxLogLimit)
	if len(entries) != logRingSize || entries[0].Seq != 51 || entries[0].Level != "warn" || next != int64(logRingSize+50) {
		t.Fatalf("first %+v next %d len %d", entries[0], next, len(entries))
	}
	page, next := log.Since(int64(logRingSize+40), 5)
	if len(page) != 5 || page[0].Seq != int64(logRingSize+41) || next != int64(logRingSize+45) {
		t.Fatalf("%+v %d", page, next)
	}
	if empty, same := log.Since(int64(logRingSize+50), 5); len(empty) != 0 || same != int64(logRingSize+50) {
		t.Fatal(empty, same)
	}
	log.Close()
	for _, name := range []string{"server.log", "server.log.1", "server.log.2"} {
		info, err := os.Stat(filepath.Join(filepath.Dir(path), name))
		if err != nil || info.Size() > 4096 {
			t.Fatalf("%s: %v %v", name, info, err)
		}
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatal("only two rotated files are kept")
	}
	// A new log (agent restart) reloads the tail; an old cursor starts over.
	reloaded := newServerLog(path)
	defer reloaded.Close()
	entries, _ = reloaded.Since(0, maxLogLimit)
	if len(entries) == 0 || !strings.HasPrefix(entries[len(entries)-1].Message, fmt.Sprintf("line %d ", logRingSize+49)) {
		t.Fatalf("reloaded %d", len(entries))
	}
	if restarted, _ := reloaded.Since(int64(logRingSize+50), 3); len(restarted) != 3 || restarted[0].Seq != 1 {
		t.Fatalf("%+v", restarted)
	}
	long := reloaded.Add("info", strings.Repeat("y", maxLogMessageSize+10))
	if len(long.Message) > maxLogMessageSize+4 {
		t.Fatal("messages are truncated")
	}
}

func TestRedactSpans(t *testing.T) {
	text := "a 😀 pw=hunter2 and key=abc"
	// 😀 is two UTF-16 units, so "hunter2" starts at JS index 8.
	spans := []SecretSpan{{Start: 8, End: 15, Kind: "password"}, {Start: 24, End: 27, Kind: "key"}, {Start: 25, End: 26, Kind: "inner"}}
	if got := RedactSpans(text, spans); got != "a 😀 pw=[secret:password] and key=[secret:key]" {
		t.Fatal(got)
	}
	if got := RedactSpans("abc", []SecretSpan{{Start: -1, End: 99, Kind: ""}}); got != "[secret:secret]" {
		t.Fatal(got)
	}
	if got := RedactSpans("abc", nil); got != "abc" {
		t.Fatal(got)
	}
}
