//go:build windows

package proc

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

type groupSys struct {
	job     windows.Handle
	process windows.Handle
}

var (
	ntdll           = windows.NewLazySystemDLL("ntdll.dll")
	ntResumeProcess = ntdll.NewProc("NtResumeProcess")
)

// start creates the process suspended, assigns it to a kill-on-close job and
// only then resumes it, so no descendant can escape the job.
func (g *Group) start() error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return fmt.Errorf("proc: CreateJobObject: %w", err)
	}
	info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return fmt.Errorf("proc: SetInformationJobObject: %w", err)
	}
	if g.cmd.SysProcAttr == nil {
		g.cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	g.cmd.SysProcAttr.CreationFlags |= windows.CREATE_SUSPENDED | windows.CREATE_NEW_PROCESS_GROUP
	if err := g.cmd.Start(); err != nil {
		windows.CloseHandle(job)
		return err
	}
	ph, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE|0x0800 /*PROCESS_SUSPEND_RESUME*/ |windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(g.cmd.Process.Pid))
	if err != nil {
		_ = g.cmd.Process.Kill()
		windows.CloseHandle(job)
		return fmt.Errorf("proc: OpenProcess: %w", err)
	}
	if err := windows.AssignProcessToJobObject(job, ph); err != nil {
		_ = g.cmd.Process.Kill()
		windows.CloseHandle(ph)
		windows.CloseHandle(job)
		return fmt.Errorf("proc: AssignProcessToJobObject: %w", err)
	}
	if r, _, _ := ntResumeProcess.Call(uintptr(ph)); r != 0 {
		_ = windows.TerminateJobObject(job, 1)
		windows.CloseHandle(ph)
		windows.CloseHandle(job)
		return fmt.Errorf("proc: NtResumeProcess: status 0x%x", r)
	}
	g.sys = groupSys{job: job, process: ph}
	return nil
}

func (g *Group) kill() error {
	if g.sys.job == 0 {
		return ErrNotStarted
	}
	return windows.TerminateJobObject(g.sys.job, 1)
}

// interrupt sends CTRL_BREAK to the new process group (console apps), then
// relies on Terminate's grace timer for everything else.
func (g *Group) interrupt() error {
	err := windows.GenerateConsoleCtrlEvent(windows.CTRL_BREAK_EVENT, uint32(g.cmd.Process.Pid))
	if err != nil {
		return err
	}
	return nil
}

func (g *Group) close() error {
	var errs []error
	if g.sys.process != 0 {
		errs = append(errs, windows.CloseHandle(g.sys.process))
		g.sys.process = 0
	}
	if g.sys.job != 0 {
		errs = append(errs, windows.CloseHandle(g.sys.job))
		g.sys.job = 0
	}
	return errors.Join(errs...)
}

func detach(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= windows.DETACHED_PROCESS | windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_BREAKAWAY_FROM_JOB
	cmd.SysProcAttr.HideWindow = true
}

func alive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == 259 // STILL_ACTIVE
}

// The Job Object (KILL_ON_JOB_CLOSE) ends the tree with its owner, so the
// child registry is not used on Windows.
const registrySupported = false

func groupExists(int) bool               { return false }
func killGroup(int) error                { return nil }
func startTime(int) (string, error)      { return "", nil }
func bootID() string                     { return "" }
func sessionID() int                     { return 0 }
func groupMembers(int) ([]member, error) { return nil, nil }
