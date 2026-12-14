// Package download streams a bounded response into a file, publishing only complete downloads.
package download

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

func Save(body io.Reader, target string, maximumBytes int64, commit func(string, int64) error) (int64, error) {
	temporary, err := os.CreateTemp(filepath.Dir(target), ".download-*")
	if err != nil {
		return 0, err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	written, err := io.Copy(temporary, io.LimitReader(body, maximumBytes+1))
	closeErr := temporary.Close()
	if err != nil {
		return 0, err
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if written > maximumBytes {
		return 0, errors.New("HTTP download exceeds its size limit")
	}
	if commit == nil {
		commit = func(path string, _ int64) error { return os.Rename(path, target) }
	}
	if err := commit(temporaryPath, written); err != nil {
		return 0, err
	}
	return written, nil
}
