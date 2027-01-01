package hosted

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Local packages: installing a server package from a directory on disk
// instead of from Dyner, for developer tools (cmd/hosted-dev). Everything
// after the download is the regular path: the same manifest validation,
// compatibility check, install layout, sandbox, host ops and listeners.

// LocalPackage is a server package read from a directory holding app.json
// and, beside it, content/ with the entry file and server.assets archives.
type LocalPackage struct {
	Dir      string
	StoreID  string
	Manifest map[string]any
	Package  *Package
}

// LocalStoreID is the store id of a local package: the manifest's
// updates.storeId when it is valid, else local/<id>.
func LocalStoreID(manifest map[string]any) (string, error) {
	if updates, ok := manifest["updates"].(map[string]any); ok {
		if id, _ := updates["storeId"].(string); ValidStoreID(id) {
			return id, nil
		}
	}
	id, _ := manifest["id"].(string)
	if storeID := "local/" + strings.ToLower(id); ValidStoreID(storeID) {
		return storeID, nil
	}
	return "", errors.New("app.json needs an id or updates.storeId usable as <owner>/<app>")
}

// ReadLocalPackage reads and validates dir/app.json.
func ReadLocalPackage(dir string) (*LocalPackage, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, "app.json"))
	if err != nil {
		return nil, err
	}
	var manifest map[string]any
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("app.json is invalid: %w", err)
	}
	pkg, err := ParsePackage(manifest)
	if err != nil {
		return nil, err
	}
	storeID, err := LocalStoreID(manifest)
	if err != nil {
		return nil, err
	}
	return &LocalPackage{Dir: dir, StoreID: storeID, Manifest: manifest, Package: pkg}, nil
}

// contentFile finds a published file: content/<name>, else <name>.
func (p *LocalPackage) contentFile(name string) (string, error) {
	for _, candidate := range []string{filepath.Join(p.Dir, "content", filepath.FromSlash(name)), filepath.Join(p.Dir, filepath.FromSlash(name))} {
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s is missing from %s/content", name, p.Dir)
}

// release stages the package like a download: the entry in memory, each
// asset archive copied into a staging folder (writeRelease moves them).
func (m *Manager) localRelease(p *LocalPackage) (*release, error) {
	// Revalidate from the manifest, like a download, so nothing set on
	// p after ReadLocalPackage bypasses validation.
	pkg, err := ParsePackage(p.Manifest)
	if err != nil {
		return nil, err
	}
	if err := m.compatible(pkg.Server); err != nil {
		return nil, err
	}
	entryPath, err := p.contentFile(pkg.Server.Entry)
	if err != nil {
		return nil, err
	}
	entry, err := readLimited(entryPath, maxEntryBytes)
	if err != nil {
		return nil, err
	}
	if len(entry) == 0 {
		return nil, errors.New("the server entry file is empty")
	}
	if _, err := unpackEntry(entry); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(entry)
	result := &release{Manifest: p.Manifest, Package: pkg, Version: pkg.Version, Entry: entry, EntrySHA256: hex.EncodeToString(sum[:]), Source: "local " + p.Dir}
	result.RevisionID = "local-" + result.EntrySHA256[:12]
	if version, _ := p.Manifest["version"].(string); version != "" {
		result.Version = version
	}
	if len(pkg.Server.Assets) == 0 {
		return result, nil
	}
	if err := os.MkdirAll(m.Root(), 0o700); err != nil {
		return nil, err
	}
	if result.staging, err = os.MkdirTemp(m.Root(), ".staging-"); err != nil {
		return nil, err
	}
	result.Assets, result.AssetSHA256 = map[string]string{}, map[string]string{}
	for i, asset := range pkg.Server.Assets {
		source, err := p.contentFile(asset.Archive)
		if err == nil {
			target := filepath.Join(result.staging, fmt.Sprintf("asset-%d", i))
			var digest string
			if digest, err = copyLimited(source, target, maxAssetBytes); err == nil {
				err = checkZip(target, asset.Archive)
			}
			result.Assets[asset.Archive], result.AssetSHA256[asset.Archive] = target, digest
		}
		if err != nil {
			result.cleanup()
			return nil, err
		}
	}
	return result, nil
}

// InstallLocal installs p, or reinstalls it over an existing install of
// the same store id (keeping data/, the ports and config), and starts it.
// config holds owner configuration (including owner-only `paths` grants
// and ffmpegPath), validated against the package schema and stored before
// the server starts. Installing grants every permission the manifest
// declares, exactly as an owner-approved install from the store does.
func (m *Manager) InstallLocal(ctx context.Context, p *LocalPackage, config map[string]any) (Entry, error) {
	if p == nil || p.Package == nil {
		return Entry{}, errors.New("no package")
	}
	source := func(context.Context, string) (*release, error) {
		rel, err := m.localRelease(p)
		if err != nil {
			return nil, err
		}
		if err := m.storeLocalConfig(p.StoreID, rel.Package, config); err != nil {
			rel.cleanup()
			return nil, err
		}
		return rel, nil
	}
	if _, err := m.get(p.StoreID); err != nil {
		if s := m.loadInstalled(p.StoreID); s == nil {
			return m.install(ctx, p.StoreID, source)
		}
	}
	return m.updateFrom(ctx, p.StoreID, false, source)
}

func (m *Manager) storeLocalConfig(storeID string, pkg *Package, values map[string]any) error {
	if len(values) == 0 {
		return nil
	}
	path := filepath.Join(m.installDir(storeID), "config.json")
	stored, err := readConfigFile(path)
	if err != nil {
		return err
	}
	if stored, err = mergeConfig(pkg.Server.Config, stored, values); err != nil {
		return err
	}
	return writeConfigFile(path, stored)
}

// loadInstalled registers an install found on disk (as Start does) without
// starting it. It returns nil when storeID has no install record.
func (m *Manager) loadInstalled(storeID string) *server {
	record, err := readInstallRecord(filepath.Join(m.installDir(storeID), "install.json"))
	if err != nil {
		return nil
	}
	s := m.newServer(storeID, record)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	if existing := m.servers[storeID]; existing != nil {
		return existing
	}
	m.servers[storeID] = s
	return s
}

func readLimited(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s is too large", filepath.Base(path))
	}
	return data, err
}

func copyLimited(source, target string, limit int64) (string, error) {
	in, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, digest), io.LimitReader(in, limit+1))
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err == nil && written > limit {
		err = fmt.Errorf("%s is too large", filepath.Base(source))
	}
	return hex.EncodeToString(digest.Sum(nil)), err
}
