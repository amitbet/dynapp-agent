package hosted

import (
	"bytes"
	"context"
	"io/fs"
	"runtime"
	"strconv"
	"sync"

	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/experimental"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	wazerosys "github.com/tetratelabs/wazero/sys"
)

// ENOSPC for quota failures.
//
// wazero's experimental/sys.Errno has no ENOSPC: an FS can only return
// errnos from a fixed list, and anything else reaches the guest as EIO.
// So a quota failure returns errnoNoSpace (which wazero turns into EIO)
// and records the goroutine that hit it. A function listener on the WASI
// calls that can grow a mount sees the EIO on the same goroutine, right
// after the call, and rewrites it to WASI's ENOSPC before the guest
// reads it. A guest runs on one goroutine at a time, so the mark cannot
// leak between guests. If a wazero upgrade stopped honouring the
// rewrite, the guest would see EIO instead; TestDiskQuotaENOSPC catches
// that.

// errnoNoSpace is outside experimental/sys's list on purpose (EIO in the
// guest unless the listener rewrites it).
const errnoNoSpace = experimentalsys.Errno(0x7e00)

const (
	wasiErrnoIO    = 29 // wasip1 ErrnoIo
	wasiErrnoNoSpc = 51 // wasip1 ErrnoNospc
)

// noSpaceCalls are the WASI functions whose FS calls can return
// errnoNoSpace.
var noSpaceCalls = map[string]bool{
	"fd_write": true, "fd_pwrite": true, "path_open": true, "fd_filestat_set_size": true,
	"fd_allocate": true, "path_create_directory": true,
}

var noSpaceMarks sync.Map // goroutine id → struct{}

func markNoSpace() { noSpaceMarks.Store(goroutineID(), struct{}{}) }

// goroutineID parses "goroutine N [" from the current stack header. It is
// only called on the rare quota-failure and EIO paths.
func goroutineID() uint64 {
	var buf [64]byte
	n := runtime.Stack(buf[:], false)
	field := bytes.TrimPrefix(buf[:n], []byte("goroutine "))
	if i := bytes.IndexByte(field, ' '); i > 0 {
		id, _ := strconv.ParseUint(string(field[:i]), 10, 64)
		return id
	}
	return 0
}

type noSpaceListener struct{}

func (noSpaceListener) Before(context.Context, api.Module, api.FunctionDefinition, []uint64, experimental.StackIterator) {
}

func (noSpaceListener) After(_ context.Context, _ api.Module, _ api.FunctionDefinition, results []uint64) {
	if len(results) == 0 || results[0] != wasiErrnoIO {
		return
	}
	if _, marked := noSpaceMarks.LoadAndDelete(goroutineID()); marked {
		results[0] = wasiErrnoNoSpc
	}
}

func (noSpaceListener) Abort(context.Context, api.Module, api.FunctionDefinition, error) {
	noSpaceMarks.Delete(goroutineID())
}

// withNoSpaceListener adds the listener to ctx for instantiating the WASI
// host module.
func withNoSpaceListener(ctx context.Context) context.Context {
	return experimental.WithFunctionListenerFactory(ctx, experimental.FunctionListenerFactoryFunc(
		func(def api.FunctionDefinition) experimental.FunctionListener {
			if noSpaceCalls[def.Name()] {
				return noSpaceListener{}
			}
			return nil
		}))
}

func statOf(info fs.FileInfo) wazerosys.Stat_t { return wazerosys.NewStat_t(info) }

// noSpace marks this goroutine and returns errnoNoSpace.
func noSpace() experimentalsys.Errno {
	markNoSpace()
	return errnoNoSpace
}
