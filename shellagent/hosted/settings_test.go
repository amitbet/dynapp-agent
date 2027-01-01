package hosted

import (
	"context"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestSettingsPanel(t *testing.T) {
	manifest := notesManifest()
	manifest["server"].(map[string]any)["requires"] = []any{CapSettings}
	dyner := newFakeDyner(t, manifest, `globalThis.server={handle(req,ctx){
 if(ctx.api!=="dynapp:settings"||ctx.user||req.path!=="/DynApp/Settings")return {status:403};
 if(req.method==="POST")return JSON.parse(req.body).value===42?{status:204}:{status:400,body:"invalid value"};
 return {json:{title:"Example"}};}}`)
	m := newTestManager(t, dyner, t.TempDir(), nil)
	entry, err := m.Install(context.Background(), "acme/notes-server")
	if err != nil || !entry.SettingsPanel {
		t.Fatalf("%+v %v", entry, err)
	}
	if _, err = m.SettingsPanel(entry.StoreID, "wrong", nil); err == nil {
		t.Fatal("wrong instance accepted")
	}
	result, err := m.SettingsPanel(entry.StoreID, entry.InstanceID, nil)
	if err != nil || result.(map[string]any)["panel"].(map[string]any)["title"] != "Example" {
		t.Fatal(result, err)
	}
	if _, err = m.SettingsPanel(entry.StoreID, entry.InstanceID, map[string]any{"value": 42}); err != nil {
		t.Fatal(err)
	}
}
func TestDashboardTarget(t *testing.T) {
	for _, item := range []struct {
		id, path string
		status   int
	}{{"a", "/web/#/dashboard", 302}, {"b", "/web/", 404}, {"a", "//other", 404}, {"a", "/\\other", 404}, {"a", "https://other", 404}} {
		w := httptest.NewRecorder()
		dashboardHandler("a")(w, httptest.NewRequest("GET", "/.dynapp/open/"+item.id+"?path="+url.QueryEscape(item.path), nil))
		if w.Code != item.status {
			t.Fatal(item, w.Code)
		}
	}
}
