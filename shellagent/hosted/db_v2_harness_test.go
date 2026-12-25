//go:build !dbv2sqldriver

package hosted

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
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
	goTool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(goTool); err != nil {
		goTool = "go"
	}
	workDir := t.TempDir()
	initWork := exec.Command(goTool, "work", "init", root, filepath.Join(root, "wasmserver"))
	initWork.Dir = workDir
	initWork.Env = append(os.Environ(), "GOWORK=off")
	if out, err := initWork.CombinedOutput(); err != nil {
		t.Fatalf("go work init: %v\n%s", err, out)
	}
	work := filepath.Join(workDir, "go.work")
	command := exec.Command(goTool, "test", "-tags", "dbv2sqldriver", "-run", "SQLDriver", "-count=1", "./shellagent/hosted")
	command.Dir = root
	command.Env = append(os.Environ(), "GOWORK="+work)
	out, err := command.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("ok")) {
		t.Fatalf("%v\n%s", err, out)
	}
}
