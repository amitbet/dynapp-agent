package hosted

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/amitbet/dynapp-agent/serverkit"
)

func TestBackgroundDownloadAndArchive(t *testing.T) {
	var zipData bytes.Buffer
	z := zip.NewWriter(&zipData)
	for _, name := range []string{"one", "two"} {
		f, _ := z.Create(name)
		io.WriteString(f, name)
	}
	z.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/data/redirect" {
			http.Redirect(w, r, "/other", 302)
			return
		}
		w.Write(zipData.Bytes())
	}))
	defer srv.Close()
	h := &hostAPI{dataDir: t.TempDir(), client: srv.Client(), spec: testSpec(t, perm(PermNet, "connect", []any{srv.URL + "/data/"}), perm(PermBlobs), perm(PermJobs))}
	h.work.ctx, h.work.cancel = context.WithCancel(context.Background())
	defer h.close()
	op := func(name string, v any) string {
		p, _ := json.Marshal(v)
		return h.dispatch(context.Background(), name, string(p))
	}
	start := func(path string, limit int) downloadStatus {
		got := op("net.download", map[string]any{"key": "catalog", "url": srv.URL + path, "maxBytes": limit})
		if !strings.Contains(got, "running") {
			t.Fatal(got)
		}
		h.work.wg.Wait()
		return h.work.status
	}
	if got := start("/data/file", 0); got.State != "done" {
		t.Fatal(got)
	}
	if got := start("/data/redirect", 0); got.State != "failed" {
		t.Fatal(got)
	}
	if got := start("/data/file", 2); got.State != "failed" {
		t.Fatal(got)
	}
	path, _, _ := h.blobPaths("catalog")
	if b, _ := os.ReadFile(path); !bytes.Equal(b, zipData.Bytes()) {
		t.Fatal("failed replacement changed file")
	}
	if got := op("blobs.read", map[string]any{"key": "catalog", "length": 2}); !strings.Contains(got, "UEs=") {
		t.Fatal(got)
	}
	if got := op("blobs.zip", map[string]any{"key": "catalog", "offset": 1, "length": 1}); !strings.Contains(got, "dHdv") {
		t.Fatal(got)
	}
	if got := op("blobs.read", map[string]any{"key": "catalog", "length": 1 << 21}); !strings.Contains(got, "InvalidArgument") {
		t.Fatal(got)
	}
	if got := op("net.download", map[string]any{"key": "catalog", "url": srv.URL + "/other"}); !strings.Contains(got, "PermissionDenied") {
		t.Fatal(got)
	}
	for i := range h.spec.Permissions {
		saved := h.spec.Permissions[i]
		h.spec.Permissions[i] = Permission{}
		if got := op("net.download", map[string]any{}); !strings.Contains(got, "PermissionDenied") {
			t.Fatal(got)
		}
		h.spec.Permissions[i] = saved
	}
}

func TestHostedJobReschedulesAndReportsFeatures(t *testing.T) {
	d := newFakeDyner(t, notesManifest(perm(PermJobs)), `let n=0;globalThis.server={features:{custom:true,hosted:false},onJob(ctx){n++;return {afterMs:n<2?100:0}},handle(){return {json:{n}}}}`)
	m := newTestManager(t, d, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	token := d.token(t, entry.InstanceID, "acme/notes", "u7")
	waitFor(t, func() bool {
		_, _, b := doRequest(t, "GET", base+"/v1/value", token, "", nil)
		return strings.Contains(string(b), `"n":2`)
	})
	_, _, b := doRequest(t, "GET", base+"/health", "", "", nil)
	if !strings.Contains(string(b), `"custom":true`) || !strings.Contains(string(b), `"hosted":true`) {
		t.Fatal(string(b))
	}
}
func TestSubmissionIsBoundToAuthenticatedPost(t *testing.T) {
	s := &server{pkg: &Package{Server: testSpec(t, perm(PermAgent, "providers", []any{"codex"}), perm(PermSubmit))}}
	s.assistant = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := AssistantIdentityFrom(r.Context())
		if !ok || id.Sub != "alice" || !strings.HasSuffix(r.URL.Path, "/messages") {
			t.Fatal(id, r.URL)
		}
		w.WriteHeader(202)
	})
	raw := json.RawMessage(`{"submit":{"sessionId":"0123456789abcdef0123456789abcdef","message":{"sub":"bob"}}}`)
	for _, tc := range []struct {
		method string
		code   int
	}{{"GET", 403}, {"POST", 202}, {"POST", 403}} {
		w := httptest.NewRecorder()
		s.submitResponse(w, httptest.NewRequest(tc.method, "/", nil), serverkit.Identity{Sub: "alice"}, raw)
		if w.Code != tc.code {
			t.Fatal(w.Code)
		}
		if tc.code == 202 {
			s.pkg.Server = testSpec(t)
		}
	}
}
func TestPermissionExpansion(t *testing.T) {
	a := testSpec(t, perm(PermBlobs), perm(PermAgent, "providers", []any{"codex"}))
	b := testSpec(t, perm(PermBlobs), perm(PermAgent, "providers", []any{"codex", "claude"}))
	if a.covers(b) || a.covers(testSpec(t, perm(PermJobs))) || !b.covers(a) {
		t.Fatal("wrong permission comparison")
	}
}

func TestAutoUpdateCannotAddBackgroundWork(t *testing.T) {
	d := newFakeDyner(t, notesManifest(), notesSource)
	m := newTestManager(t, d, t.TempDir(), nil)
	const id = "acme/notes-server"
	initial, err := m.Install(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	d.mu.Lock()
	d.revision++
	d.manifest = notesManifest(perm(PermJobs))
	d.mu.Unlock()
	if len(m.AutoUpdateAll(context.Background())) != 0 || m.List()[0].RevisionID != initial.RevisionID {
		t.Fatal("expanded grant installed automatically")
	}
	if got, err := m.Update(context.Background(), id); err != nil || got.RevisionID == initial.RevisionID {
		t.Fatal(got, err)
	}
}
