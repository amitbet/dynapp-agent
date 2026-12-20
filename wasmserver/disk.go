package wasmserver

// DiskPath is where app.json server.disk (agent capability disk.v1)
// mounts the server's private read-write folder in the module's file
// system. Use os and path/filepath on it directly; writes past the quota
// fail with ENOSPC ("no space left on device").
const DiskPath = "/data"

type diskAPI struct{}

// Disk reports on the server.disk folder.
var Disk diskAPI

// Usage returns the bytes the folder uses (file sizes plus 512 bytes per
// file and folder) and its quota.
func (diskAPI) Usage() (used, quota int64, err error) {
	var out struct {
		UsedBytes  int64 `json:"usedBytes"`
		QuotaBytes int64 `json:"quotaBytes"`
	}
	err = Call("disk.usage", map[string]any{}, &out)
	return out.UsedBytes, out.QuotaBytes, err
}
