package exec

import (
	"os"
	osexec "os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// configure keeps the child off any console window; its stdio is piped.
func configure(cmd *osexec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}

func exitCode(ps *os.ProcessState) int { return ps.ExitCode() }

// attach puts the started child into a job object so Kill takes down its whole
// tree. shortcut: the assignment happens after CreateProcess, so a child that
// forks within microseconds of starting escapes the job; upgrade to
// CREATE_SUSPENDED plus ResumeThread if that ever shows up.
func attach(cmd *osexec.Cmd, leased bool) (kill func() error, release func(), err error) {
	job, err := newJobFor(uint32(cmd.Process.Pid), leased)
	if err != nil {
		if leased {
			return nil, nil, err
		}
		return cmd.Process.Kill, func() {}, nil
	}
	return func() error { return windows.TerminateJobObject(job, 1) },
		func() { releaseJob(job, leased) }, nil
}

func newJobFor(pid uint32, leased bool) (windows.Handle, error) {
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return 0, err
	}
	defer windows.CloseHandle(h)
	return assignToNewJob(h, leased)
}

// assignToNewJob puts process into a new job. Windows ends a leased command's
// job when its last handle closes, and only the Guest Service holds one: so
// the command ends with the service, even one that crashed.
// https://learn.microsoft.com/windows/win32/api/winnt/ns-winnt-jobobject_basic_limit_information
func assignToNewJob(process windows.Handle, leased bool) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	if leased {
		if err := setJobLimits(job, windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE); err != nil {
			windows.CloseHandle(job)
			return 0, err
		}
	}
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func setJobLimits(job windows.Handle, flags uint32) error {
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
		BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: flags},
	}
	_, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	return err
}

// releaseJob closes the job of a command that exited. What it left running in
// the background (a build server) stays, leased or not.
func releaseJob(job windows.Handle, leased bool) {
	if leased {
		setJobLimits(job, 0)
	}
	windows.CloseHandle(job)
}
