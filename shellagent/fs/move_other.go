//go:build !windows

package fs

import "os"

func movePath(source, target string, _ func(MoveProgress)) error {
	return os.Rename(source, target)
}
