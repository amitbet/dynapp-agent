package proc

import (
	"fmt"
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// StartChild owns one process tree. Always call command.Wait after success.
// A launcher may start another executable immediately, so keep its primary
// thread suspended until the kill-on-close job owns it.
func StartChild(command *exec.Cmd) (func(), error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("create child job: %w", err)
	}
	stop := sync.OnceFunc(func() { windows.CloseHandle(job) })
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		stop()
		return nil, fmt.Errorf("configure child job: %w", err)
	}

	ConfigureBackground(command)
	command.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED
	ready := make(chan struct{})
	if command.Cancel != nil {
		command.Cancel = func() error {
			// CommandContext may cancel as soon as Start returns.
			<-ready
			stop()
			return nil
		}
	}
	if err := command.Start(); err != nil {
		stop()
		return nil, err
	}
	process, err := attachSuspended(job, uint32(command.Process.Pid))
	close(ready)
	if err != nil {
		stop()
		_ = command.Process.Kill()
		_ = command.Wait()
		return nil, fmt.Errorf("supervise child process: %w", err)
	}
	// Wait independently of Cmd.Wait: descendants may hold inherited
	// pipes open, preventing Cmd.Wait from completing after launcher exit.
	go func() {
		defer windows.CloseHandle(process)
		windows.WaitForSingleObject(process, windows.INFINITE)
		stop()
	}()
	return stop, nil
}

func attachSuspended(job windows.Handle, pid uint32) (windows.Handle, error) {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return 0, err
	}
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		windows.CloseHandle(process)
		return 0, err
	}
	if err := resumeChild(pid); err != nil {
		windows.CloseHandle(process)
		return 0, err
	}
	return process, nil
}

// os/exec closes the primary thread handle. A newly created suspended
// process has one thread before its entry point runs.
func resumeChild(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID == pid {
			thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
			if err != nil {
				return err
			}
			defer windows.CloseHandle(thread)
			_, err = windows.ResumeThread(thread)
			return err
		}
	}
	return fmt.Errorf("locate initial thread: %w", err)
}
