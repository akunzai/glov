package project

import (
	"os/exec"

	"golang.org/x/sys/windows"
)

// runTree is cmd.Run that ends the programs cmd started too when its context
// ends: git.exe is a launcher of the real one, and the ssh of that one would
// keep the project's folder, where it runs, from being deleted or renamed.
func runTree(cmd *exec.Cmd) error {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return cmd.Run()
	}
	defer windows.CloseHandle(job) // what git leaves in the background (gc) goes on
	cmd.Cancel = func() error {
		err := windows.TerminateJobObject(job, 1)
		cmd.Process.Kill() // in case it was never in the job
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	cmd.Process.WithHandle(func(h uintptr) { windows.AssignProcessToJobObject(job, windows.Handle(h)) })
	return cmd.Wait()
}
