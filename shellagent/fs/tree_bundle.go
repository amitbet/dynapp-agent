package fs

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"time"
)

func prepareTreeBundle(source string) (map[string]any, error) {
	bundle, err := os.CreateTemp("", "dynapp-tree-*.tar.gz")
	if err != nil {
		return nil, err
	}
	path := bundle.Name()
	var count int
	if source != "" {
		count, err = writeTreeBundle(bundle, source)
	}
	if closeErr := bundle.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	// Callers remove their scratch files on completion. Expire an abandoned
	// file too, for example when the client closes during preparation.
	time.AfterFunc(6*time.Hour, func() { _ = os.Remove(path) })
	return map[string]any{"path": path, "size": info.Size(), "files": count}, nil
}

func writeTreeBundle(output *os.File, source string) (int, error) {
	outputInfo, err := output.Stat()
	if err != nil {
		return 0, err
	}
	info, err := os.Lstat(source)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		return 0, errors.New("Tree bundle source must be a directory")
	}
	root, err := os.OpenRoot(source)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	compressed, err := gzip.NewWriterLevel(output, gzip.BestSpeed)
	if err != nil {
		return 0, err
	}
	archive := tar.NewWriter(compressed)
	count := 0
	walkErr := iofs.WalkDir(root.FS(), ".", func(path string, entry iofs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		// The source can contain the system temp directory. Avoid reading
		// the bundle itself while it is still being written.
		if os.SameFile(info, outputInfo) {
			return nil
		}
		link := ""
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			link, err = root.Readlink(filepath.FromSlash(path))
			if err != nil {
				return err
			}
			if !filepath.IsAbs(link) {
				link = filepath.ToSlash(link)
			}
		case !info.IsDir() && !info.Mode().IsRegular():
			return fmt.Errorf("Unsupported file type in tree bundle: %s", path)
		}
		header, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return err
		}
		header.Name = path
		if err := archive.WriteHeader(header); err != nil {
			return err
		}
		if info.IsDir() {
			return nil
		}
		count++
		if !info.Mode().IsRegular() {
			return nil
		}
		file, err := root.Open(filepath.FromSlash(path))
		if err != nil {
			return err
		}
		_, err = io.CopyN(archive, file, header.Size)
		return errors.Join(err, file.Close())
	})
	return count, errors.Join(walkErr, archive.Close(), compressed.Close())
}

type treeBundleEntry struct {
	name string
	mode os.FileMode
	time time.Time
	link string
}

func extractTreeBundle(input io.Reader, root *os.Root) ([]treeBundleEntry, error) {
	compressed, err := gzip.NewReader(input)
	if err != nil {
		return nil, err
	}
	defer compressed.Close()
	compressed.Multistream(false)
	archive := tar.NewReader(compressed)
	var directories, links []treeBundleEntry
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		name, err := filepath.Localize(header.Name)
		if err != nil || (name == "." && header.Typeflag != tar.TypeDir) {
			return nil, fmt.Errorf("Invalid tree bundle path: %q", header.Name)
		}
		entry := treeBundleEntry{name: name, mode: header.FileInfo().Mode().Perm(), time: header.ModTime}
		switch header.Typeflag {
		case tar.TypeDir:
			if name != "." {
				if err := root.Mkdir(name, 0o700); err != nil {
					return nil, err
				}
			}
			directories = append(directories, entry)
		case tar.TypeSymlink:
			entry.link = header.Linkname
			links = append(links, entry)
		case tar.TypeReg:
			file, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, entry.mode)
			if err != nil {
				return nil, err
			}
			_, err = io.Copy(file, archive)
			if err = errors.Join(err, file.Close()); err != nil {
				return nil, err
			}
			if err := setTreeBundleMetadata(root, entry); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("Unsupported tree bundle entry: %q", header.Name)
		}
	}
	// Read through the gzip footer and verify its checksum before installing.
	if extra, err := io.Copy(io.Discard, compressed); err != nil || extra != 0 {
		return nil, errors.Join(errors.New("Invalid tree bundle data after archive"), err)
	}
	// Symlinks never participate in extracting any regular file or directory.
	for _, entry := range links {
		if err := root.Symlink(entry.link, entry.name); err != nil {
			return nil, err
		}
	}
	return directories, nil
}

func setTreeBundleMetadata(root *os.Root, entry treeBundleEntry) error {
	if err := root.Chmod(entry.name, entry.mode); err != nil {
		return err
	}
	if !entry.time.IsZero() {
		return root.Chtimes(entry.name, entry.time, entry.time)
	}
	return nil
}

func expandTreeBundle(bundle, target string) error {
	input, err := os.Open(bundle)
	if err != nil {
		return err
	}
	defer input.Close()
	target = filepath.Clean(target)
	parent := filepath.Dir(target)
	stage, err := os.MkdirTemp(parent, ".dynapp-tree-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	directories, err := extractTreeBundle(input, root)
	closeErr := root.Close()
	if err := errors.Join(err, closeErr); err != nil {
		return err
	}

	// Reserve a new directory exclusively. Preserve any destination that
	// appeared during the transfer, including an empty directory.
	if err := os.Mkdir(target, 0o700); err != nil {
		return err
	}
	success := false
	defer func() {
		if !success {
			_ = os.RemoveAll(target)
		}
	}()
	children, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, child := range children {
		if err := os.Rename(filepath.Join(stage, child.Name()), filepath.Join(target, child.Name())); err != nil {
			return err
		}
	}
	destination, err := os.OpenRoot(target)
	if err != nil {
		return err
	}
	defer destination.Close()
	for i := len(directories) - 1; i >= 0; i-- {
		if err := setTreeBundleMetadata(destination, directories[i]); err != nil {
			return err
		}
	}
	success = true
	return nil
}
