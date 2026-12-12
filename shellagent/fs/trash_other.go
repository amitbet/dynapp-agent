//go:build !windows

package fs

import "errors"

func recycleWindows([]string) error { return errors.ErrUnsupported }
