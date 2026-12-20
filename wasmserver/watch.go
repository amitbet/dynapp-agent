package wasmserver

import (
	"context"
	"path"
	"strings"
)

// File watching (app.json server.files "watch": true, agent capability
// fs.watch) and read-only WASI mounts (capability fs.wasi).

// WatchChange is one changed path under a server.files root. Path is a
// host path, as FS.List returns it. Op is "create", "write", "remove" or
// "rename"; a rename reports the old and the new path, so stat a path to
// learn which side it is.
type WatchChange struct {
	Path string `json:"path"`
	Op   string `json:"op"`
}

// WatchBatch is one coalesced burst of changes. Overflow lists roots
// whose events were lost (too many changes, or the OS dropped them):
// rescan them.
type WatchBatch struct {
	Changes  []WatchChange `json:"changes"`
	Overflow []string      `json:"overflow,omitempty"`
}

// FsChangeContext accompanies Server.OnFsChange.
type FsChangeContext struct {
	StoreID string `json:"storeId"`
	// Now is the delivery time in ms since the epoch.
	Now      int64         `json:"now"`
	Changes  []WatchChange `json:"changes"`
	Overflow []string      `json:"overflow,omitempty"`
}

// watchPoll is how long one fs.watch long-poll waits before Watch checks
// its context again.
const watchPoll = 30000

// Watch streams change batches until ctx ends or watching is unavailable;
// then the channel closes. It long-polls the fs.watch host op, so it needs
// a runtime where host calls run concurrently (service mode). In call
// mode the agent delivers batches to Server.OnFsChange instead and
// fs.watch answers "Unavailable", which closes the channel at once.
func (fsAPI) Watch(ctx context.Context) <-chan WatchBatch {
	out := make(chan WatchBatch)
	go func() {
		defer close(out)
		for ctx.Err() == nil {
			var batch WatchBatch
			if err := Call("fs.watch", map[string]any{"timeoutMs": watchPoll}, &batch); err != nil {
				return
			}
			if len(batch.Changes) == 0 && len(batch.Overflow) == 0 {
				continue
			}
			select {
			case out <- batch:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out
}

// GuestPath converts a host path from FS or a WatchBatch to where the
// module sees it in its read-only WASI mount (capability fs.wasi), for
// os.Open and friends. macOS and Linux paths are unchanged; on Windows
// C:\Photos\a.jpg becomes /c/Photos/a.jpg and \\nas\share\x becomes
// /unc/nas/share/x.
func (fsAPI) GuestPath(hostPath string) string {
	slashed := strings.ReplaceAll(hostPath, `\`, "/")
	switch {
	case strings.HasPrefix(hostPath, `\\`):
		return path.Clean("/unc/" + strings.TrimLeft(slashed, "/"))
	case len(hostPath) >= 2 && hostPath[1] == ':' && (hostPath[0]|0x20 >= 'a' && hostPath[0]|0x20 <= 'z'):
		return path.Clean("/" + strings.ToLower(hostPath[:1]) + "/" + slashed[2:])
	}
	return path.Clean(hostPath)
}
