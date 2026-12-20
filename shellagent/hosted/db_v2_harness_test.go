//go:build !dbv2sqldriver

package hosted

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"testing"
)

// TestSQLDriverNativeHarness runs db_v2_sqldriver_test.go: the Go SDK's
// database/sql driver natively against a real hostAPI. The wasmserver
// module is separate, so this builds the package again in a temporary Go
// workspace that uses both modules.
func TestSQLDriverNativeHarness(t *testing.T) {
	if testing.Short() {
		t.Skip("rebuilds the package in a Go workspace")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	version := regexp.MustCompile(`(?m)^go (\S+)$`).FindSubmatch(mod)
	if version == nil {
		t.Fatal("no go directive in go.mod")
	}
	work := filepath.Join(t.TempDir(), "go.work")
	content := "go " + string(version[1]) + "\n\nuse (\n\t" + strconvQuote(root) + "\n\t" + strconvQuote(filepath.Join(root, "wasmserver")) + "\n)\n"
	if err := os.WriteFile(work, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goTool); err != nil {
		goTool = "go"
	}
	command := exec.Command(goTool, "test", "-tags", "dbv2sqldriver", "-run", "SQLDriver", "-count=1", "./shellagent/hosted")
	command.Dir = root
	command.Env = append(os.Environ(), "GOWORK="+work)
	out, err := command.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("ok")) {
		t.Fatalf("%v\n%s", err, out)
	}
}

func strconvQuote(path string) string {
	return `"` + filepath.ToSlash(path) + `"`
}
