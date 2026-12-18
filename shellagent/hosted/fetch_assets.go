package hosted

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// Downloading server.assets archives with the entry (section 4c). With a
// runnable archive (sha256-verified), the archive is streamed to disk and
// the entry and assets are extracted from it. Without one, each file comes
// from the per-file content route and its digest is recorded.

const assetFetchTimeout = 30 * time.Minute

// streamingClient is the download client without an overall deadline short
// enough to cut off large archives (the context bounds the transfer).
func (m *Manager) streamingClient() *http.Client {
	client := *m.httpClient()
	client.Timeout = assetFetchTimeout
	return &client
}

// downloadTo streams target into file (at most limit bytes) and returns
// the sha256 of what it wrote.
func (m *Manager) downloadTo(ctx context.Context, target string, limit int64, file io.Writer) (string, int64, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", 0, err
	}
	if token := m.accountToken(); token != "" && sameOrigin(target, m.dynerBase()) {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := m.streamingClient().Do(request)
	if err != nil {
		return "", 0, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", 0, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	digest := sha256.New()
	written, err := io.Copy(io.MultiWriter(file, digest), io.LimitReader(response.Body, limit+1))
	if err != nil {
		return "", written, err
	}
	if written > limit {
		return "", written, errors.New("the download is too large")
	}
	return hex.EncodeToString(digest.Sum(nil)), written, nil
}

func (m *Manager) fetchWithAssets(parent context.Context, result *release, runnableURL, runnableSHA256, storeID string) error {
	ctx, cancel := context.WithTimeout(parent, assetFetchTimeout)
	defer cancel()
	if err := os.MkdirAll(m.Root(), 0o700); err != nil {
		return err
	}
	staging, err := os.MkdirTemp(m.Root(), ".staging-")
	if err != nil {
		return err
	}
	result.staging = staging
	result.Assets, result.AssetSHA256 = map[string]string{}, map[string]string{}
	spec := result.Package.Server
	if runnable := strings.TrimSpace(runnableURL); runnable != "" {
		archivePath := filepath.Join(staging, "content.zip")
		file, err := os.OpenFile(archivePath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		limit := int64(maxArchiveBytes + maxAssets*maxAssetBytes)
		sum, _, err := m.downloadTo(ctx, runnable, limit, file)
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("could not download the server package: %w", err)
		}
		if expected := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(runnableSHA256), "sha256:")); expected != "" && expected != sum {
			return errors.New("the server package failed sha256 verification")
		}
		reader, err := zip.OpenReader(archivePath)
		if err != nil {
			return errors.New("Dyner returned an invalid server package")
		}
		defer reader.Close()
		entry, err := extractZipFile(&reader.Reader, spec.Entry, maxEntryBytes, nil)
		if err != nil {
			return err
		}
		result.Entry, result.Source = entry, "runnable"
		for _, asset := range spec.Assets {
			target := filepath.Join(staging, "asset-"+fmt.Sprint(len(result.Assets)))
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
			if err != nil {
				return err
			}
			digest := sha256.New()
			_, err = extractZipFile(&reader.Reader, asset.Archive, maxAssetBytes, io.MultiWriter(out, digest))
			if closeErr := out.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
			if err := checkZip(target, asset.Archive); err != nil {
				return err
			}
			result.Assets[asset.Archive], result.AssetSHA256[asset.Archive] = target, hex.EncodeToString(digest.Sum(nil))
		}
		_ = os.Remove(archivePath)
		return nil
	}
	base := m.dynerBase()
	var entryBuffer limitedBuffer
	entryBuffer.limit = maxEntryBytes
	if _, _, err := m.downloadTo(ctx, contentURL(base, storeID, result.RevisionID, spec.Entry), maxEntryBytes, &entryBuffer); err != nil {
		return fmt.Errorf("could not download %s: %w", spec.Entry, err)
	}
	result.Entry, result.Source = entryBuffer.data, "content"
	for _, asset := range spec.Assets {
		target := filepath.Join(staging, "asset-"+fmt.Sprint(len(result.Assets)))
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		sum, _, err := m.downloadTo(ctx, contentURL(base, storeID, result.RevisionID, asset.Archive), maxAssetBytes, out)
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return fmt.Errorf("could not download %s: %w", asset.Archive, err)
		}
		if err := checkZip(target, asset.Archive); err != nil {
			return err
		}
		result.Assets[asset.Archive], result.AssetSHA256[asset.Archive] = target, sum
	}
	return nil
}

func checkZip(file, name string) error {
	reader, err := zip.OpenReader(file)
	if err != nil {
		return fmt.Errorf("server.assets %s is not a zip archive", name)
	}
	return reader.Close()
}

// extractZipFile copies one named file out of reader: into out, or into
// memory when out is nil.
func extractZipFile(reader *zip.Reader, name string, limit int64, out io.Writer) ([]byte, error) {
	for _, file := range reader.File {
		if strings.TrimPrefix(path.Clean(strings.ReplaceAll(file.Name, "\\", "/")), "./") != name {
			continue
		}
		if file.UncompressedSize64 > uint64(limit) {
			return nil, fmt.Errorf("%s is too large", name)
		}
		opened, err := file.Open()
		if err != nil {
			return nil, err
		}
		defer opened.Close()
		if out == nil {
			data, err := io.ReadAll(io.LimitReader(opened, limit+1))
			if err == nil && int64(len(data)) > limit {
				err = fmt.Errorf("%s is too large", name)
			}
			return data, err
		}
		written, err := io.Copy(out, io.LimitReader(opened, limit+1))
		if err == nil && written > limit {
			err = fmt.Errorf("%s is too large", name)
		}
		return nil, err
	}
	return nil, fmt.Errorf("the server package does not contain %s", name)
}

type limitedBuffer struct {
	data  []byte
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(b.data)+len(p) > b.limit+1 {
		return 0, errors.New("too large")
	}
	b.data = append(b.data, p...)
	return len(p), nil
}
