package hosted

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"time"
)

const (
	maxEntryBytes      = 64 << 20
	maxArchiveBytes    = 64 << 20
	maxAppDetailBytes  = 4 << 20
	fetchTimeout       = 2 * time.Minute
	contentRoutePrefix = "/api/v1/client/apps/"
)

var storeIDPattern = apiIDPattern

// ValidStoreID reports whether id is "<owner>/<app>".
func ValidStoreID(id string) bool { return storeIDPattern.MatchString(id) }

var revisionIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// release is a downloaded server package revision.
type release struct {
	RevisionID  string
	Version     string
	Manifest    map[string]any
	Package     *Package
	Entry       []byte
	EntrySHA256 string
	// Source says where the entry came from: "runnable" (the revision's
	// sha256-verified content archive) or "content" (the per-file route).
	Source string
	// Assets maps each server.assets archive to its staged file;
	// AssetSHA256 holds their digests. cleanup removes the staging folder.
	Assets      map[string]string
	AssetSHA256 map[string]string
	staging     string
}

// cleanup removes staged files that writeRelease did not move.
func (r *release) cleanup() {
	if r != nil && r.staging != "" {
		_ = os.RemoveAll(r.staging)
	}
}

// contentURL is Dyner's per-file route for a published revision.
func contentURL(base, storeID, revisionID, file string) string {
	owner, app, _ := strings.Cut(storeID, "/")
	escaped := make([]string, 0, 4)
	for _, part := range strings.Split(file, "/") {
		escaped = append(escaped, url.PathEscape(part))
	}
	return strings.TrimRight(base, "/") + contentRoutePrefix + url.PathEscape(owner) + "/" + url.PathEscape(app) + "/content/" +
		url.PathEscape(revisionID) + "/" + strings.Join(escaped, "/")
}

// latestRevisionID reads only the app details and returns the id of the
// revision fetchRelease would install.
func (m *Manager) latestRevisionID(ctx context.Context, storeID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	owner, app, _ := strings.Cut(storeID, "/")
	body, err := m.download(ctx, m.dynerBase()+"/api/v1/apps/"+url.PathEscape(owner)+"/"+url.PathEscape(app), maxAppDetailBytes)
	if err != nil {
		return "", fmt.Errorf("could not load %s from Dyner: %w", storeID, err)
	}
	var detail struct {
		LatestRevision *struct {
			ID string `json:"id"`
		} `json:"latestRevision"`
		Revisions []struct {
			ID string `json:"id"`
		} `json:"revisions"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return "", errors.New("Dyner returned invalid app details")
	}
	if detail.LatestRevision != nil {
		return detail.LatestRevision.ID, nil
	}
	if len(detail.Revisions) > 0 {
		return detail.Revisions[0].ID, nil
	}
	return "", nil
}

// fetchRelease reads GET <dyner>/api/v1/apps/<owner>/<app>, validates the
// latest revision's server block and downloads its entry file: from the
// revision's runnable archive (verified against runnable_sha256) when there
// is one, else from the per-file content route.
func (m *Manager) fetchRelease(parent context.Context, storeID string) (*release, error) {
	ctx, cancel := context.WithTimeout(parent, fetchTimeout)
	defer cancel()
	base := m.dynerBase()
	owner, app, _ := strings.Cut(storeID, "/")
	detailURL := base + "/api/v1/apps/" + url.PathEscape(owner) + "/" + url.PathEscape(app)
	body, err := m.download(ctx, detailURL, maxAppDetailBytes)
	if err != nil {
		return nil, fmt.Errorf("could not load %s from Dyner: %w", storeID, err)
	}
	type revision struct {
		ID             string         `json:"id"`
		Version        string         `json:"version"`
		Manifest       map[string]any `json:"manifest"`
		RunnableURL    string         `json:"runnable_url"`
		RunnableSHA256 string         `json:"runnable_sha256"`
		Tombstoned     *string        `json:"tombstoned_at"`
	}
	var detail struct {
		LatestRevision *revision  `json:"latestRevision"`
		Revisions      []revision `json:"revisions"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return nil, errors.New("Dyner returned invalid app details")
	}
	chosen := detail.LatestRevision
	if chosen == nil && len(detail.Revisions) > 0 {
		chosen = &detail.Revisions[0]
	}
	if chosen == nil {
		return nil, fmt.Errorf("%s has no published revision", storeID)
	}
	if !revisionIDPattern.MatchString(chosen.ID) {
		return nil, errors.New("Dyner returned an invalid revision id")
	}
	pkg, err := ParsePackage(chosen.Manifest)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", storeID, err)
	}
	if err := m.compatible(pkg.Server); err != nil {
		return nil, err
	}
	result := &release{RevisionID: chosen.ID, Version: chosen.Version, Manifest: chosen.Manifest, Package: pkg}
	if result.Version == "" {
		result.Version = pkg.Version
	}
	if len(pkg.Server.Assets) > 0 {
		if err := m.fetchWithAssets(parent, result, chosen.RunnableURL, chosen.RunnableSHA256, storeID); err != nil {
			result.cleanup()
			return nil, err
		}
	} else if runnable := strings.TrimSpace(chosen.RunnableURL); runnable != "" {
		entry, err := m.entryFromArchive(ctx, runnable, chosen.RunnableSHA256, pkg.Server.Entry)
		if err != nil {
			return nil, err
		}
		result.Entry, result.Source = entry, "runnable"
	} else {
		entry, err := m.download(ctx, contentURL(base, storeID, chosen.ID, pkg.Server.Entry), maxEntryBytes)
		if err != nil {
			return nil, fmt.Errorf("could not download %s: %w", pkg.Server.Entry, err)
		}
		result.Entry, result.Source = entry, "content"
	}
	if len(result.Entry) == 0 {
		result.cleanup()
		return nil, errors.New("the server entry file is empty")
	}
	if _, err := unpackEntry(result.Entry); err != nil {
		result.cleanup()
		return nil, err
	}
	sum := sha256.Sum256(result.Entry)
	result.EntrySHA256 = hex.EncodeToString(sum[:])
	return result, nil
}

func (m *Manager) entryFromArchive(ctx context.Context, archiveURL, expectedSHA256, entry string) ([]byte, error) {
	archive, err := m.download(ctx, archiveURL, maxArchiveBytes)
	if err != nil {
		return nil, fmt.Errorf("could not download the server package: %w", err)
	}
	if expected := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(expectedSHA256), "sha256:")); expected != "" {
		sum := sha256.Sum256(archive)
		if hex.EncodeToString(sum[:]) != expected {
			return nil, errors.New("the server package failed sha256 verification")
		}
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		return nil, errors.New("Dyner returned an invalid server package")
	}
	for _, file := range reader.File {
		name := strings.TrimPrefix(path.Clean(strings.ReplaceAll(file.Name, "\\", "/")), "./")
		if name != entry {
			continue
		}
		if file.UncompressedSize64 > maxEntryBytes {
			return nil, errors.New("the server entry file is too large")
		}
		opened, err := file.Open()
		if err != nil {
			return nil, err
		}
		defer opened.Close()
		data, err := io.ReadAll(io.LimitReader(opened, maxEntryBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxEntryBytes {
			return nil, errors.New("the server entry file is too large")
		}
		return data, nil
	}
	return nil, fmt.Errorf("the server package does not contain %s", entry)
}

// download GETs target. The account token goes only to the Dyner origin.
func (m *Manager) download(ctx context.Context, target string, limit int64) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Accept", "application/json, */*")
	if token := m.accountToken(); token != "" && sameOrigin(target, m.dynerBase()) {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := m.httpClient().Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("response is too large")
	}
	return data, nil
}

func sameOrigin(a, b string) bool {
	left, err1 := url.Parse(a)
	right, err2 := url.Parse(b)
	return err1 == nil && err2 == nil && left.Scheme != "" && strings.EqualFold(left.Scheme, right.Scheme) && strings.EqualFold(left.Host, right.Host)
}
