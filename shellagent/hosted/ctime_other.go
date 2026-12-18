//go:build !darwin && !linux && !windows

package hosted

import "io/fs"

func createdMs(info fs.FileInfo) int64 { return info.ModTime().UnixMilli() }
