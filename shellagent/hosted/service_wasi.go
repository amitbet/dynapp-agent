package hosted

import (
	"context"
	"encoding/binary"
	"io/fs"
	"time"

	"github.com/tetratelabs/wazero/api"
	esys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

// The service runtime's doorbell and idle poll.
//
// /dynapp/events is a read-only character device. A read returns one byte
// while at least one async host op has completed and not yet been taken
// with host_done, and EAGAIN otherwise. Opened non-blocking (Go does this
// for any file that is not regular or a directory), the guest's reader
// parks in its runtime's netpoll, which ends up in WASI poll_oneoff with
// an fd_read subscription for it.
//
// servicePoll replaces wazero's poll_oneoff. wazero answers a
// non-blocking fd_read subscription as ready at once, so a parked reader
// would spin; this version blocks until the doorbell rings, the earliest
// relative clock subscription is due, or the runtime is shut down.
//
// Every fd_read subscription is treated as the doorbell. That is sound
// because the doorbell is the only pollable file in the sandbox: stdin is
// empty, stdout/stderr are write-only log writers, and other mounts hold
// regular files and directories, which guest runtimes (Go's included)
// never register with their poller because they are always ready. An
// fd_read subscription on such a file would at worst wait for the next
// completion or timer instead of returning at once.

const (
	serviceDeviceMount = "/dynapp"
	serviceDeviceName  = "events"

	wasiErrnoSuccess = 0
	wasiErrnoBadf    = 8
	wasiErrnoFault   = 21
	wasiErrnoIntr    = 27
	wasiErrnoInval   = 28
	wasiErrnoNotsup  = 58

	wasiEventClock   = 0
	wasiEventFdRead  = 1
	wasiEventFdWrite = 2

	wasiSubscriptionSize = 48
	wasiEventSize        = 32
)

// serviceFS is the /dynapp mount: the root directory and the events
// device.
type serviceFS struct {
	esys.UnimplementedFS
	inst *serviceInstance
}

var (
	serviceDirStat    = sys.Stat_t{Mode: fs.ModeDir | 0o500, Nlink: 1}
	serviceDeviceStat = sys.Stat_t{Mode: fs.ModeDevice | fs.ModeCharDevice | 0o400, Nlink: 1}
)

func (f serviceFS) OpenFile(path string, flag esys.Oflag, _ fs.FileMode) (esys.File, esys.Errno) {
	if flag&(esys.O_WRONLY|esys.O_RDWR|esys.O_CREAT|esys.O_TRUNC|esys.O_APPEND) != 0 {
		return nil, esys.EROFS
	}
	switch path {
	case "", ".":
		return &serviceDir{}, 0
	case serviceDeviceName:
		return &doorbellFile{inst: f.inst, nonblock: flag&esys.O_NONBLOCK != 0}, 0
	}
	return nil, esys.ENOENT
}

func (f serviceFS) Stat(path string) (sys.Stat_t, esys.Errno) {
	switch path {
	case "", ".":
		return serviceDirStat, 0
	case serviceDeviceName:
		return serviceDeviceStat, 0
	}
	return sys.Stat_t{}, esys.ENOENT
}

func (f serviceFS) Lstat(path string) (sys.Stat_t, esys.Errno) { return f.Stat(path) }

type serviceDir struct{ esys.UnimplementedFile }

func (*serviceDir) IsDir() (bool, esys.Errno)      { return true, 0 }
func (*serviceDir) Stat() (sys.Stat_t, esys.Errno) { return serviceDirStat, 0 }
func (*serviceDir) Close() esys.Errno              { return 0 }
func (*serviceDir) Readdir(int) ([]esys.Dirent, esys.Errno) {
	return []esys.Dirent{{Name: serviceDeviceName, Type: fs.ModeDevice | fs.ModeCharDevice}}, 0
}

// doorbellFile implements esys.PollableFile.
type doorbellFile struct {
	esys.UnimplementedFile
	inst     *serviceInstance
	nonblock bool
}

func (*doorbellFile) IsDir() (bool, esys.Errno)      { return false, 0 }
func (*doorbellFile) Stat() (sys.Stat_t, esys.Errno) { return serviceDeviceStat, 0 }
func (*doorbellFile) Close() esys.Errno              { return 0 }
func (f *doorbellFile) IsNonblock() bool             { return f.nonblock }
func (f *doorbellFile) SetNonblock(enable bool) esys.Errno {
	f.nonblock = enable
	return 0
}

// Read never consumes anything: completions are taken with host_done.
func (f *doorbellFile) Read(p []byte) (int, esys.Errno) {
	if len(p) == 0 {
		return 0, 0
	}
	if f.inst.hasCompletions() {
		p[0] = 1
		return 1, 0
	}
	if !f.nonblock {
		// A blocking read waits like poll_oneoff would.
		f.inst.waitDoorbell(-1)
		if f.inst.hasCompletions() {
			p[0] = 1
			return 1, 0
		}
		return 0, esys.EINTR
	}
	return 0, esys.EAGAIN
}

// Poll is used only by wazero's own poll_oneoff, which servicePoll
// replaces; it is here for completeness.
func (f *doorbellFile) Poll(flag esys.Pflag, timeoutMillis int32) (bool, esys.Errno) {
	if flag != esys.POLLIN {
		return false, esys.ENOTSUP
	}
	if f.inst.hasCompletions() || timeoutMillis == 0 {
		return f.inst.hasCompletions(), 0
	}
	f.inst.waitDoorbell(time.Duration(timeoutMillis) * time.Millisecond)
	return f.inst.hasCompletions(), 0
}

// servicePoll is the poll_oneoff host function of service runtimes.
func servicePoll(ctx context.Context, mod api.Module, stack []uint64) {
	in, out := uint32(stack[0]), uint32(stack[1])
	count, resultCount := uint32(stack[2]), uint32(stack[3])
	inst := serviceInstanceFrom(ctx)
	stack[0] = uint64(inst.poll(mod, in, out, count, resultCount))
}

// poll implements poll_oneoff for this instance. inst may be nil (no
// instance in ctx); then fd_read subscriptions are never ready.
func (inst *serviceInstance) poll(mod api.Module, in, out, count, resultCount uint32) uint32 {
	if count == 0 {
		return wasiErrnoInval
	}
	mem := mod.Memory()
	subs, ok := mem.Read(in, count*wasiSubscriptionSize)
	if !ok {
		return wasiErrnoFault
	}
	if _, ok := mem.Read(out, count*wasiEventSize); !ok {
		return wasiErrnoFault
	}
	const none = time.Duration(-1)
	timeout := none
	var clocks, reads, writes []uint32
	for i := uint32(0); i < count; i++ {
		sub := subs[i*wasiSubscriptionSize : (i+1)*wasiSubscriptionSize]
		switch sub[8] {
		case wasiEventClock:
			// subscription_clock: id u32 @16, timeout u64 @24,
			// precision u64 @32, flags u16 @40.
			switch binary.LittleEndian.Uint16(sub[40:42]) {
			case 0:
			case 1: // abstime, unsupported like wazero's poll_oneoff
				return wasiErrnoNotsup
			default:
				return wasiErrnoInval
			}
			d := time.Duration(binary.LittleEndian.Uint64(sub[24:32]))
			if d < 0 { // overflowed u64
				d = time.Duration(1<<63 - 1)
			}
			if timeout == none || d < timeout {
				timeout = d
			}
			clocks = append(clocks, i)
		case wasiEventFdRead:
			reads = append(reads, i)
		case wasiEventFdWrite:
			writes = append(writes, i)
		default:
			return wasiErrnoInval
		}
	}
	if inst != nil {
		inst.noteMemory(mod)
		inst.polls.Add(1)
	}
	ready := inst != nil && inst.hasCompletions()
	clockDue := timeout == 0
	// fd_write subscriptions are acknowledged at once (wazero reports
	// ENOTSUP for them too), so they never block.
	if !ready && !clockDue && len(writes) == 0 {
		if inst == nil {
			if timeout > 0 {
				time.Sleep(timeout)
				clockDue = true
			}
		} else {
			var interrupted bool
			ready, clockDue, interrupted = inst.block(timeout, len(reads) > 0)
			if interrupted {
				return wasiErrnoIntr
			}
		}
	} else if inst != nil {
		inst.watch.yield()
	}
	var events uint32
	write := func(index uint32, kind byte, errno uint16, readable bool) {
		event := make([]byte, wasiEventSize)
		copy(event[0:8], subs[index*wasiSubscriptionSize:index*wasiSubscriptionSize+8])
		binary.LittleEndian.PutUint16(event[8:10], errno)
		event[10] = kind
		if readable {
			binary.LittleEndian.PutUint64(event[16:24], 1)
		}
		mem.Write(out+events*wasiEventSize, event)
		events++
	}
	if ready {
		for _, i := range reads {
			write(i, wasiEventFdRead, wasiErrnoSuccess, true)
		}
	}
	for _, i := range writes {
		write(i, wasiEventFdWrite, wasiErrnoNotsup, false)
	}
	if clockDue || events == 0 && len(clocks) > 0 {
		for _, i := range clocks {
			write(i, wasiEventClock, wasiErrnoSuccess, false)
		}
	}
	if !mem.WriteUint32Le(resultCount, events) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

// block waits for a completion (when doorbell), timeout (negative: none)
// or shutdown. The wait is a yield for the watchdog.
func (inst *serviceInstance) block(timeout time.Duration, doorbell bool) (ready, clockDue, interrupted bool) {
	inst.watch.pause()
	defer inst.watch.resume()
	inst.sleeps.Add(1)
	var timer <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	var bell <-chan struct{}
	if doorbell {
		bell = inst.ops.bell
	}
	for {
		select {
		case <-bell:
			if inst.hasCompletions() {
				return true, false, false
			}
			// A stale ring (the completions were already taken): wait on.
		case <-timer:
			return inst.hasCompletions(), true, false
		case <-inst.ctx.Done():
			return false, false, true
		}
	}
}

// waitDoorbell blocks until a completion, timeout (negative: none) or
// shutdown.
func (inst *serviceInstance) waitDoorbell(timeout time.Duration) {
	if inst.hasCompletions() {
		return
	}
	inst.block(timeout, true)
}
