//go:build !plan9 && !windows

package grace

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

const signalChildEnv = "GRACE_SIGNAL_CHILD"

func TestMain(m *testing.M) {
	switch os.Getenv(signalChildEnv) {
	case "":
		os.Exit(m.Run())
	case "status":
		ExitWithSignalStatus()
	}
	syscall.Kill(os.Getpid(), syscall.SIGTERM)
	time.Sleep(time.Minute)
	os.Exit(2)
}

func exitCodeOnSigterm(t *testing.T, mode string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), signalChildEnv+"="+mode)
	err := cmd.Run()
	var exitErr *exec.ExitError
	if err == nil {
		return 0
	}
	if !errors.As(err, &exitErr) {
		t.Fatalf("run child: %v", err)
	}
	return exitErr.ExitCode()
}

// Servers shut down on SIGTERM and report a clean exit.
func TestInterruptExitsZeroByDefault(t *testing.T) {
	if code := exitCodeOnSigterm(t, "default"); code != 0 {
		t.Fatalf("exit code %d, want 0", code)
	}
}

// A batch caller that is terminated did not finish its work, so its exit
// status says so the way a shell reports a process killed by that signal.
func TestInterruptExitsWithSignalStatus(t *testing.T) {
	if code := exitCodeOnSigterm(t, "status"); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("exit code %d, want %d", code, 128+int(syscall.SIGTERM))
	}
}
