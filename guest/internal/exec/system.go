package exec

import (
	"io"
	"os"
	osexec "os/exec"
	"runtime"
)

// sysChild is a process started with os/exec in the Guest Service's own account.
type sysChild struct {
	cmd     *osexec.Cmd
	stdout  io.ReadCloser
	stderr  io.ReadCloser
	kill    func() error
	release func()
}

func (c *sysChild) Pid() int              { return c.cmd.Process.Pid }
func (c *sysChild) Stdout() io.ReadCloser { return c.stdout }
func (c *sysChild) Stderr() io.ReadCloser { return c.stderr }
func (c *sysChild) Kill() error           { return c.kill() }
func (c *sysChild) Close()                { c.release() }

func (c *sysChild) Wait() int {
	c.cmd.Wait() // an error here is just a non-zero exit, carried by ExitCode
	return exitCode(c.cmd.ProcessState)
}

func startSystem(p StartParams) (child, io.WriteCloser, error) {
	cmd := osexec.Command(p.Argv[0], p.Argv[1:]...)
	cmd.Dir = p.Cwd
	if len(p.Env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), p.Env, runtime.GOOS == "windows")
	}
	return launch(cmd, p.Stdin, p.Lease != "")
}

// launch starts cmd with explicit OS pipes rather than Cmd.StdoutPipe/StderrPipe
// so Wait returns as soon as the direct child exits even if a descendant keeps
// stdout or stderr open.
func launch(cmd *osexec.Cmd, withStdin, leased bool) (child, io.WriteCloser, error) {
	var pipes []*os.File
	closeAll := func() {
		for _, f := range pipes {
			_ = f.Close()
		}
	}
	var inR, inW *os.File
	if withStdin {
		var err error
		inR, inW, err = os.Pipe()
		if err != nil {
			return nil, nil, err
		}
		pipes = append(pipes, inR, inW)
		cmd.Stdin = inR
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		closeAll()
		return nil, nil, err
	}
	pipes = append(pipes, outR, outW)
	errR, errW, err := os.Pipe()
	if err != nil {
		closeAll()
		return nil, nil, err
	}
	pipes = append(pipes, errR, errW)

	cmd.Stdout = outW
	cmd.Stderr = errW
	configure(cmd)
	if err := cmd.Start(); err != nil {
		closeAll()
		return nil, nil, err
	}
	kill, release, err := attach(cmd, leased)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		closeAll()
		return nil, nil, err
	}
	_ = outW.Close()
	_ = errW.Close()
	var in io.WriteCloser
	if inR != nil {
		_ = inR.Close()
		in = inW
	}
	return &sysChild{cmd, outR, errR, kill, release}, in, nil
}
