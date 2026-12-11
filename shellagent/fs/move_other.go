//go:build !windows

package fs

import "os"

func movePath(source, target string) error {
	return os.Rename(source, target)
}
