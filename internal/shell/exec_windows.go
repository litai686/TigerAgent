//go:build windows

package shell

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"syscall"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/executil"
	"mvdan.cc/sh/v3/interp"
)

// defaultKillTimeout matches mvdan's DefaultExecHandler default.
const defaultKillTimeout = 2 * time.Second

// createNewProcessGroup is the Windows CreationFlags value that creates a
// process in a new process group. This allows the cancellation handler to
// identify and kill the entire process tree.
const createNewProcessGroup = 0x00000200

// isolateProcess sets SysProcAttr so the child runs in its own process
// group. On Windows this enables process-tree identification for taskkill.
func isolateProcess(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= createNewProcessGroup
	executil.HideWindow(cmd)
}

// processGroupExecHandler returns an ExecHandlerFunc that creates processes
// in a new process group and kills the entire process tree on context
// cancellation.
//
// interp.DefaultExecHandler on Windows only calls TerminateProcess on the
// main process. If the command spawned child processes, those children
// survive and keep inherited stdout/stderr pipe handles open. This causes
// cmd.Wait() to block indefinitely because the pipe copy goroutines never
// see EOF. Using taskkill /T /F ensures the entire process tree is
// terminated, releasing all pipe handles so cmd.Wait() can return.
func processGroupExecHandler(killTimeout time.Duration) interp.ExecHandlerFunc {
	return func(ctx context.Context, args []string) error {
		hc := interp.HandlerCtx(ctx)
		path, err := interp.LookPathDir(hc.Dir, hc.Env, args[0])
		if err != nil {
			fmt.Fprintln(hc.Stderr, err)
			return interp.ExitStatus(127)
		}

		cmd := exec.Cmd{
			Path:   path,
			Args:   args,
			Env:    execEnvList(hc.Env),
			Dir:    hc.Dir,
			Stdin:  hc.Stdin,
			Stdout: hc.Stdout,
			Stderr: hc.Stderr,
		}
		isolateProcess(&cmd)

		err = cmd.Start()
		if err == nil {
			stopf := context.AfterFunc(ctx, func() {
				killProcessTree(cmd.Process.Pid)
			})
			defer stopf()

			err = cmd.Wait()
		}

		return exitStatusFromError(ctx, hc.Stderr, err)
	}
}

// killProcessTree kills a process and all its descendants on Windows.
// It uses taskkill /T /F which reliably terminates the entire process
// tree by calling TerminateProcess on every process in the tree.
func killProcessTree(pid int) {
	killCmd := executil.Command("taskkill", "/T", "/F", "/PID", fmt.Sprintf("%d", pid))
	killCmd.Stdout = io.Discard
	killCmd.Stderr = io.Discard
	_ = killCmd.Run()
}

// exitStatusFromError translates an exec error into an interp exit status.
// On Windows, signals are not used, so the implementation is simpler than
// the Unix version.
func exitStatusFromError(ctx context.Context, stderr io.Writer, err error) error {
	if err == nil {
		return nil
	}
	switch err := err.(type) {
	case *exec.ExitError:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return interp.ExitStatus(uint8(err.ExitCode()))
	case *exec.Error:
		fmt.Fprintf(stderr, "%v\n", err)
		return interp.ExitStatus(127)
	default:
		return err
	}
}
