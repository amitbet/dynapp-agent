package hosted

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// ImportOptions describes `dynapp-shell-agent hosted import-db`.
type ImportOptions struct {
	// StateDir is the agent state directory (installs live under
	// StateDir/hosted-servers).
	StateDir string
	StoreID  string
	// Database is "main" (db.sqlite) or a name declared in server.store
	// "databases".
	Database string
	// Source is the SQLite file to copy.
	Source string
	// Replace allows overwriting a database that already has data.
	Replace bool
	// HealthClient probes whether the server is running (tests).
	HealthClient *http.Client
}

// ImportResult reports a finished import.
type ImportResult struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// ImportDatabase copies an SQLite file into a stopped server's data folder
// with VACUUM INTO, then checks the copy with PRAGMA quick_check. It
// refuses undeclared names and running servers.
func ImportDatabase(ctx context.Context, opts ImportOptions) (ImportResult, error) {
	var result ImportResult
	if !apiIDPattern.MatchString(opts.StoreID) {
		return result, fmt.Errorf("invalid store id %q (owner/app)", opts.StoreID)
	}
	owner, app, _ := strings.Cut(opts.StoreID, "/")
	dir := filepath.Join(opts.StateDir, "hosted-servers", owner, app)
	record, err := readInstallRecord(filepath.Join(dir, "install.json"))
	if errors.Is(err, os.ErrNotExist) {
		return result, fmt.Errorf("%s is not installed under %s", opts.StoreID, opts.StateDir)
	}
	if err != nil {
		return result, err
	}
	pkg, err := ParsePackage(record.Manifest)
	if err != nil {
		return result, fmt.Errorf("the installed manifest is invalid: %w", err)
	}
	spec := pkg.Server
	switch {
	case !spec.Has(PermStore):
		return result, fmt.Errorf("%s does not declare server.store", opts.StoreID)
	case opts.Database != "main" && !spec.HasDatabase(opts.Database):
		return result, fmt.Errorf("%s does not declare database %q in server.store (declared: %s)", opts.StoreID, opts.Database, declaredList(spec))
	}
	if running, err := serverAnswers(ctx, opts.HealthClient, record.Port); err != nil {
		return result, err
	} else if running {
		return result, fmt.Errorf("%s is running on port %d; stop it first (DynApp settings, or stop the agent)", opts.StoreID, record.Port)
	}
	data := filepath.Join(dir, "data")
	if _, err := os.Stat(data + ".previous"); err == nil {
		return result, errors.New("an interrupted snapshot restore is pending; start the agent once to finish it")
	}
	info, err := os.Stat(opts.Source)
	if err != nil {
		return result, err
	}
	if !info.Mode().IsRegular() {
		return result, fmt.Errorf("%s is not a file", opts.Source)
	}
	target := databaseFile(data, opts.Database)
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return result, err
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		if journal, err := os.Stat(target + suffix); err == nil && journal.Size() > 0 {
			return result, fmt.Errorf("%s has an uncheckpointed journal; start and stop the server once, then retry", filepath.Base(target))
		}
	}
	if existing, err := os.Stat(target); err == nil && existing.Size() > 0 && !opts.Replace {
		return result, fmt.Errorf("%s already has data; pass --replace to overwrite it", target)
	}
	var suffix [6]byte
	_, _ = rand.Read(suffix[:])
	staged := target + ".import-" + hex.EncodeToString(suffix[:])
	defer os.Remove(staged)
	if err := vacuumInto(ctx, opts.Source, staged); err != nil {
		return result, fmt.Errorf("copying %s: %w", opts.Source, err)
	}
	if err := quickCheck(staged); err != nil {
		return result, fmt.Errorf("the copy failed PRAGMA quick_check: %w", err)
	}
	if err := os.Chmod(staged, 0o600); err != nil {
		return result, err
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(target + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return result, err
		}
	}
	if err := os.Rename(staged, target); err != nil {
		return result, err
	}
	copied, err := os.Stat(target)
	if err != nil {
		return result, err
	}
	return ImportResult{Path: target, Bytes: copied.Size()}, nil
}

func declaredList(spec *Spec) string {
	names := append([]string{"main"}, spec.Databases()...)
	return strings.Join(names, ", ")
}

// serverAnswers reports whether the server's loopback listener answers
// /health.
func serverAnswers(ctx context.Context, client *http.Client, port int) (bool, error) {
	if port <= 0 {
		return false, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/health", port), nil)
	if err != nil {
		return false, err
	}
	response, err := client.Do(request)
	if err != nil {
		return false, nil
	}
	defer response.Body.Close()
	var health map[string]any
	body, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if json.Unmarshal(body, &health) != nil {
		return false, nil
	}
	_, ok := health["ok"]
	return ok, nil
}

// vacuumInto writes a compact, consistent copy of source to target.
func vacuumInto(ctx context.Context, source, target string) error {
	absolute, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	path := filepath.ToSlash(absolute)
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.ExecContext(ctx, "VACUUM INTO ?", target)
	return err
}
