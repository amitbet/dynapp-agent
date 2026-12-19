//go:build windows

package proc

import (
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var killOnClose struct {
	once sync.Once
	job  windows.Handle
}

// childJob is a job object that kills its processes when the agent exits
// (its handle closes with the agent process).
func childJob() windows.Handle {
	killOnClose.once.Do(func() {
		job, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			_ = windows.CloseHandle(job)
			return
		}
		killOnClose.job = job
	})
	return killOnClose.job
}

// ConfigureChild prepares a helper process the agent supervises: no
// console window; AttachChild then ties it to the agent's lifetime.
func ConfigureChild(command *exec.Cmd) {
	ConfigureBackground(command)
}

// AttachChild puts a started process in the agent's kill-on-close job.
func AttachChild(command *exec.Cmd) {
	job := childJob()
	if job == 0 || command.Process == nil {
		return
	}
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(command.Process.Pid))
	if err != nil {
		return
	}
	defer windows.CloseHandle(process)
	_ = windows.AssignProcessToJobObject(job, process)
}

// KillChild kills the process.
func KillChild(command *exec.Cmd) {
	if command != nil && command.Process != nil {
		_ = command.Process.Kill()
	}
}
