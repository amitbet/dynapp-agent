package hosted

import (
	"errors"
	"strings"
)

// validateNamespace rejects host paths that reach outside the plain local
// file namespace before anything touches the file system. On Windows that
// is \\?\ and \\.\ device paths, UNC shares (unless one of roots is itself
// a UNC share), alternate data streams and reserved device names. goos is
// a parameter so the rules are testable on every OS.
func validateNamespace(p string, roots []string, goos string) error {
	if p == "" || strings.ContainsRune(p, 0) {
		return errors.New("invalid path")
	}
	if goos != "windows" {
		return nil
	}
	normalized := strings.ReplaceAll(p, "/", `\`)
	for _, prefix := range []string{`\\?\`, `\\.\`, `\??\`} {
		if strings.HasPrefix(normalized, prefix) {
			return errors.New("device and extended-length paths are not allowed")
		}
	}
	unc := strings.HasPrefix(normalized, `\\`)
	if unc {
		allowed := false
		for _, root := range roots {
			if strings.HasPrefix(strings.ReplaceAll(root, "/", `\`), `\\`) && !strings.HasPrefix(strings.ReplaceAll(root, "/", `\`), `\\?\`) && !strings.HasPrefix(strings.ReplaceAll(root, "/", `\`), `\\.\`) {
				allowed = true
			}
		}
		if !allowed {
			return errors.New("network (UNC) paths are allowed only under a network folder the owner chose")
		}
		if strings.Contains(normalized, ":") {
			return errors.New("alternate data streams are not allowed")
		}
	} else {
		if len(normalized) < 3 || !isLetter(normalized[0]) || normalized[1] != ':' || normalized[2] != '\\' {
			return errors.New("the path must start with a drive letter")
		}
		if strings.Contains(normalized[2:], ":") {
			return errors.New("alternate data streams are not allowed")
		}
	}
	for _, part := range strings.Split(normalized, `\`) {
		base := strings.ToUpper(strings.TrimRight(part, ". "))
		if dot := strings.IndexByte(base, '.'); dot >= 0 {
			base = base[:dot]
		}
		switch base {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
			return errors.New("device names are not allowed")
		}
		if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9' {
			return errors.New("device names are not allowed")
		}
	}
	return nil
}

func isLetter(b byte) bool { return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' }
