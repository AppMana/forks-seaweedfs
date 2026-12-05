//go:build !plan9 && !windows

package shell

import (
	"errors"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

const pipedShellChildEnv = "SHELL_PIPED_SIGTERM_CHILD"

// A piped session ended by a signal (timeout(1) ends a step this way) did not
// run its commands, so it must not exit 0 as if every command succeeded.
func TestPipedShellTerminatedBySignalExitsNonZero(t *testing.T) {
	if os.Getenv(pipedShellChildEnv) != "" {
		runPipedShellUntilTerminated()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPipedShellTerminatedBySignalExitsNonZero$")
	cmd.Env = append(os.Environ(), pipedShellChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("piped shell terminated by SIGTERM: err %v, output %s", err, out)
	}
	if code := exitErr.ExitCode(); code != 128+int(syscall.SIGTERM) {
		t.Fatalf("exit code %d, want %d; output %s", code, 128+int(syscall.SIGTERM), out)
	}
}

func runPipedShellUntilTerminated() {
	// a master that accepts connections and never answers keeps the session
	// waiting, as a session waiting for the admin lock does
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(3)
	}
	stdin, err := os.CreateTemp("", "piped-shell")
	if err != nil {
		os.Exit(3)
	}
	stdin.WriteString("lock\nunlock\n")
	stdin.Seek(0, 0)
	os.Stdin = stdin

	go func() {
		time.Sleep(200 * time.Millisecond)
		syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}()
	masters := listener.Addr().String()
	filerGroup := ""
	RunShell(ShellOptions{
		Masters:        &masters,
		FilerGroup:     &filerGroup,
		GrpcDialOption: grpc.WithTransportCredentials(insecure.NewCredentials()),
		ConnectTimeout: time.Minute,
	})
	os.Exit(0)
}
