// SPDX-FileCopyrightText: 2026 Latere AI
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package host

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"latere.ai/x/topos/machine"
)

// detachArg makes the test binary leave a process in a session of its
// own behind, as a daemon a command starts does, and exit.
const detachArg = "test-detach"

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == detachArg {
		os.Exit(detach(os.Args[2]))
	}
	os.Exit(m.Run())
}

// detach starts a process that outlives this one, holding every
// descriptor this one has, and writes its pid to the file pid.
func detach(pid string) int {
	cmd := exec.Command("/bin/sleep", "60")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		fmt.Println(err)
		return 1
	}
	if err := os.WriteFile(pid, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		fmt.Println(err)
		return 1
	}
	return 0
}

// TestADaemonACommandLeftHoldsNoCall: a process that left the command's
// group keeps the output and the directory's descriptor open past the
// shell's exit, and the call still returns, with what the shell wrote and
// the directory it ended in.
func TestADaemonACommandLeftHoldsNoCall(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, redirect := range map[string]string{"output inherited": "", "output redirected": " >/dev/null 2>&1 </dev/null"} {
		t.Run(name, func(t *testing.T) {
			f := open(t)
			if err := os.Mkdir(filepath.Join(f.work, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			pidFile := filepath.Join(f.h.SpillDir(), "daemon.pid")
			t.Cleanup(func() {
				b, err := os.ReadFile(pidFile)
				if err != nil {
					t.Error(err)
					return
				}
				pid, err := strconv.Atoi(string(b))
				if err != nil {
					t.Error(err)
					return
				}
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					t.Error(err)
				}
			})
			// A test binary built for coverage reports a missing GOCOVERDIR in
			// its output, which is the command's here.
			env := map[string]string{"GOCOVERDIR": t.TempDir()}
			start := time.Now()
			res := run(t, f.h, machine.ExecRequest{
				Command:   machine.ShellQuote(exe) + " " + detachArg + " " + machine.ShellQuote(pidFile) + redirect + "; cd sub; echo started",
				Env:       env,
				ReportDir: true, Timeout: 30 * time.Second,
			})
			if took := time.Since(start); took > 20*time.Second {
				t.Fatalf("the call returned after %s", took)
			}
			if strings.TrimSpace(string(res.Output)) != "started" || res.Dir != filepath.Join(f.work, "sub") || res.ExitCode != 0 || res.TimedOut {
				t.Fatalf("%+v, output %q", res, res.Output)
			}
		})
	}
}
