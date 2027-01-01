package wasmserver

// Link makes a hard link to the regular file at guest path from, named to.
// Unlike os.Link it works across server.files folders on one file system.
// Requires server.files with "write": true and agent capability fs.links.
// Error codes: CrossDevice and Unsupported (copy the file instead),
// AlreadyExists, NotFound, PermissionDenied.
func (fsAPI) Link(from, to string) error {
	return Call("fs.link", map[string]string{"from": from, "to": to}, nil)
}

// Rename moves a file or folder, also between two server.files folders on
// one file system, replacing an existing file. Requirements and error codes
// are those of Link.
func (fsAPI) Rename(from, to string) error {
	return Call("fs.rename", map[string]string{"from": from, "to": to}, nil)
}

// Space returns the free and total bytes of the file system holding guest
// path (the quota for /data). Agent capability fs.space.
func (fsAPI) Space(path string) (free, total int64, err error) {
	var out struct {
		FreeBytes  int64 `json:"freeBytes"`
		TotalBytes int64 `json:"totalBytes"`
	}
	err = Call("fs.space", map[string]string{"path": path}, &out)
	return out.FreeBytes, out.TotalBytes, err
}
