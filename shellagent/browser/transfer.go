package browser

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const maxUploadBytes = 1 << 30

// upload collects the files the app chose for a page's file input.
type upload struct {
	session string
	node    int64
	dir     string
	files   []string
	current *os.File
	total   int64
}

func (u *upload) write(root, name string, start bool, data []byte) error {
	if u.session == "" {
		return errors.New("no page is waiting for a file")
	}
	if start {
		if err := u.closeCurrent(); err != nil {
			return err
		}
		if u.dir == "" {
			if err := os.MkdirAll(root, 0o700); err != nil {
				return err
			}
			dir, err := os.MkdirTemp(root, "upload-")
			if err != nil {
				return err
			}
			u.dir = dir
		}
		// A folder per file keeps two files of one name apart.
		dir := filepath.Join(u.dir, fmt.Sprint(len(u.files)))
		if err := os.Mkdir(dir, 0o700); err != nil {
			return err
		}
		file, err := os.OpenFile(filepath.Join(dir, safeName(name)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		u.current = file
		u.files = append(u.files, file.Name())
	}
	if u.current == nil {
		return errors.New("the file was not started")
	}
	if u.total += int64(len(data)); u.total > maxUploadBytes {
		return errors.New("files are limited to 1 GB in total")
	}
	_, err := u.current.Write(data)
	return err
}

func (u *upload) closeCurrent() error {
	if u.current == nil {
		return nil
	}
	err := u.current.Close()
	u.current = nil
	return err
}

func (u *upload) finish() []string {
	if u.closeCurrent() != nil {
		return nil
	}
	return u.files
}

// reset forgets the pending chooser. Files already handed to a page stay
// until the browser starts again, because the page reads them when it submits.
func (u *upload) reset() {
	pending := u.current != nil
	_ = u.closeCurrent()
	if pending && u.dir != "" {
		_ = os.RemoveAll(u.dir)
	}
	*u = upload{}
}

// safeName turns a name from a page or an app into a plain file name.
func safeName(name string) string {
	name = name[strings.LastIndexAny(name, `/\`)+1:]
	name = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || strings.ContainsRune(`<>:"|?*`, r) {
			return '_'
		}
		return r
	}, name)
	name = strings.Trim(name, ". ")
	if extension := filepath.Ext(name); len(name) > 180 && len(extension) < 20 {
		name = strings.ToValidUTF8(name[:180-len(extension)], "") + extension
	} else if len(name) > 180 {
		name = strings.ToValidUTF8(name[:180], "")
	}
	stem, _, _ := strings.Cut(strings.ToUpper(name), ".")
	switch stem {
	case "", "CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "LPT1", "LPT2", "LPT3":
		return "file-" + name
	}
	return name
}

// downloadsDir is a variable so tests do not write to the real folder.
var downloadsDir = func() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Downloads"), nil
}

// saveDownload moves a finished download to the Downloads folder without
// replacing anything there.
func saveDownload(partial, name string) (string, error) {
	defer os.Remove(partial)
	dir, err := downloadsDir()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	source, err := os.Open(partial)
	if err != nil {
		return "", err
	}
	defer source.Close()
	name = safeName(name)
	extension := filepath.Ext(name)
	for attempt := 0; attempt < 1000; attempt++ {
		candidate := name
		if attempt > 0 {
			candidate = fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, extension), attempt, extension)
		}
		path := filepath.Join(dir, candidate)
		// A link never replaces a file and keeps the download marks the
		// system checks before opening it. Other volumes need a copy.
		if err := os.Link(partial, path); err == nil {
			return path, nil
		} else if errors.Is(err, os.ErrExist) {
			continue
		}
		target, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, err = io.Copy(target, source)
		if closeErr := target.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(target.Name())
			return "", err
		}
		return target.Name(), nil
	}
	return "", errors.New("too many files with this name")
}
