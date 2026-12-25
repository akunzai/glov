package main

import (
	"bufio"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// The test program plays glov, which starts another that plays ssh, and is
// killed.
func TestChildrenEndWithAKilledGlov(t *testing.T) {
	const env = "GLOV_TEST_JOB"
	again := func(part string) *exec.Cmd {
		c := exec.Command(os.Args[0], "-test.run=^TestChildrenEndWithAKilledGlov$")
		c.Env = append(os.Environ(), env+"="+part)
		return c
	}
	switch os.Getenv(env) {
	case "glov":
		if err := endWithChildren(); err != nil {
			t.Fatal(err)
		}
		ssh := again("ssh")
		if err := ssh.Start(); err != nil {
			t.Fatal(err)
		}
		os.Stdout.WriteString("ssh " + strconv.Itoa(ssh.Process.Pid) + "\n")
		time.Sleep(time.Minute)
		return
	case "ssh":
		time.Sleep(time.Minute)
		return
	}
	glov := again("glov")
	out, err := glov.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := glov.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	pid, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "ssh ")))
	if err != nil {
		glov.Process.Kill()
		t.Fatalf("%q: %v", line, err)
	}
	ssh, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		glov.Process.Kill()
		t.Fatal(err)
	}
	defer windows.CloseHandle(ssh)
	if s, _ := windows.WaitForSingleObject(ssh, 0); s != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("ssh is not running: %#x", s)
	}
	glov.Process.Kill()
	if s, _ := windows.WaitForSingleObject(ssh, 10_000); s != windows.WAIT_OBJECT_0 {
		t.Errorf("ssh outlives glov: %#x", s)
	}
	glov.Wait()
}
