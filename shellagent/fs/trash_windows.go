package fs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	createFileOperation = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
	createShellItem     = windows.NewLazySystemDLL("shell32.dll").NewProc("SHCreateItemFromParsingName")
	clsidFileOperation  = shellGUID("{3AD05575-8857-4850-9277-11B85BDB8E09}")
	iidFileOperation    = shellGUID("{947AAB5F-0A5C-4C13-B4D6-4BF7836FC9F8}")
	iidShellItem        = shellGUID("{43826D1E-E718-42EE-BC55-A1E261C37BFE}")
	iidProgressSink     = shellGUID("{04B0F1A7-9490-44BC-96E1-4296A31252E2}")
	iidUnknown          = shellGUID("{00000000-0000-0000-C000-000000000046}")
)

func shellGUID(value string) windows.GUID {
	id, err := windows.GUIDFromString(value)
	if err != nil {
		panic(err)
	}
	return id
}

// IFileOperation vtable slots, including the inherited IUnknown methods.
const (
	release                 = 2
	setOperationFlags       = 5
	deleteItem              = 18
	performOperations       = 21
	getAnyOperationsAborted = 22
)

type shellObject struct{ vtable *[23]uintptr }

func (o *shellObject) release() {
	syscall.SyscallN(o.vtable[release], uintptr(unsafe.Pointer(o)))
}

func shellError(hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	if uint32(hr)>>16 == 0x8007 {
		return syscall.Errno(hr & 0xffff)
	}
	return fmt.Errorf("Windows Shell error 0x%08X", uint32(hr))
}

// Run IFileOperation on one STA thread. Queue all paths before executing so
// a parsing error cannot leave a partially submitted batch.
func recycleWindows(paths []string) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// S_FALSE means this thread was already initialized and still needs a matching uninitialize.
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED); err != nil && err != syscall.Errno(1) {
		return err
	}
	defer windows.CoUninitialize()

	var op *shellObject
	hr, _, _ := createFileOperation.Call(uintptr(unsafe.Pointer(&clsidFileOperation)), 0, 1, /* CLSCTX_INPROC_SERVER */
		uintptr(unsafe.Pointer(&iidFileOperation)), uintptr(unsafe.Pointer(&op)))
	if err := shellError(hr); err != nil {
		return err
	}
	defer op.release()

	const (
		noUI            = 0x0614 // FOF_SILENT | FOF_NOCONFIRMATION | FOF_NOCONFIRMMKDIR | FOF_NOERRORUI
		recycleOnDelete = 0x00080000
		earlyFailure    = 0x00100000
	)
	hr, _, _ = syscall.SyscallN(op.vtable[setOperationFlags], uintptr(unsafe.Pointer(op)), noUI|recycleOnDelete|earlyFailure)
	if err := shellError(hr); err != nil {
		return err
	}
	for _, path := range paths {
		if err := op.queueRecycle(path); err != nil {
			return &os.PathError{Op: "recycle", Path: path, Err: err}
		}
	}
	hr, _, _ = syscall.SyscallN(op.vtable[performOperations], uintptr(unsafe.Pointer(op)))
	if err := shellError(hr); err != nil {
		return err
	}
	var aborted int32
	hr, _, _ = syscall.SyscallN(op.vtable[getAnyOperationsAborted], uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(&aborted)))
	if err := shellError(hr); err != nil {
		return err
	}
	if aborted != 0 {
		return errors.New("Windows canceled the operation or could not recycle an item")
	}
	// The Shell can skip an individual item without failing the batch.
	for _, path := range paths {
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("Windows did not recycle %q", path)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (op *shellObject) queueRecycle(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(absolute)
	if err != nil {
		return err
	}
	var item *shellObject
	hr, _, _ := createShellItem.Call(uintptr(unsafe.Pointer(name)), 0, uintptr(unsafe.Pointer(&iidShellItem)), uintptr(unsafe.Pointer(&item)))
	if err := shellError(hr); err != nil {
		return err
	}
	defer item.release()
	hr, _, _ = syscall.SyscallN(op.vtable[deleteItem], uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(item)), uintptr(unsafe.Pointer(&recycleSink)))
	return shellError(hr)
}

// Veto permanent deletes on volumes where the Shell cannot recycle.
func preDeleteItem(_ uintptr, flags uintptr, _ uintptr) uintptr {
	const recycleIfPossible = 0x80 // TSF_DELETE_RECYCLE_IF_POSSIBLE
	if flags&recycleIfPossible == 0 {
		return 0x80004004 /* E_ABORT */
	}
	return 0
}

// A stateless, process-lifetime IFileOperationProgressSink. The unused methods
// still require the correct argument counts for the Windows callback ABI.
var recycleSink = &recycleSinkTable
var recycleSinkTable = func() [19]uintptr {
	noop1 := windows.NewCallback(func(uintptr) uintptr { return 0 })
	noop2 := windows.NewCallback(func(uintptr, uintptr) uintptr { return 0 })
	noop3 := windows.NewCallback(func(uintptr, uintptr, uintptr) uintptr { return 0 })
	noop4 := windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr) uintptr { return 0 })
	noop5 := windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr, uintptr) uintptr { return 0 })
	noop6 := windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr { return 0 })
	noop7 := windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr { return 0 })
	noop8 := windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr { return 0 })
	return [19]uintptr{
		windows.NewCallback(func(self uintptr, iid *windows.GUID, out *uintptr) uintptr {
			*out = 0
			if *iid != iidProgressSink && *iid != iidUnknown {
				return 0x80004002
			}
			*out = self
			return 0
		}),
		windows.NewCallback(func(uintptr) uintptr { return 2 }), windows.NewCallback(func(uintptr) uintptr { return 1 }),
		noop1, noop2, // StartOperations, FinishOperations
		noop4, noop6, // Rename
		noop5, noop7, // Move
		noop5, noop7, // Copy
		windows.NewCallback(preDeleteItem), noop5,
		noop4, noop8, // New
		noop3, noop1, noop1, noop1, // UpdateProgress, ResetTimer, PauseTimer, ResumeTimer
	}
}()
