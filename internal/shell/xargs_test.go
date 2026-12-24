package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"mvdan.cc/sh/v3/interp"
	"mvdan.cc/sh/v3/syntax"
)

func TestNormalizeXargsArgs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		in      []string
		want    []string
		wantErr string
	}{
		{name: "attached value", in: []string{"-n1", "echo"}, want: []string{"-n", "1", "echo"}},
		{name: "separate value", in: []string{"-n", "1", "echo"}, want: []string{"-n", "1", "echo"}},
		{name: "multi digit value", in: []string{"-n10", "echo"}, want: []string{"-n", "10", "echo"}},
		{name: "equals form", in: []string{"-n=5", "echo"}, want: []string{"-n", "5", "echo"}},
		{name: "long form separate", in: []string{"--n", "4", "echo"}, want: []string{"-n", "4", "echo"}},
		{name: "long form equals", in: []string{"--n=4", "echo"}, want: []string{"-n", "4", "echo"}},
		{name: "long form negative", in: []string{"--n", "-1", "echo"}, wantErr: "positive integer"},
		{name: "long form zero", in: []string{"--n=0", "echo"}, wantErr: "positive integer"},
		{name: "cluster with attached value", in: []string{"-tn2", "grep"}, want: []string{"-t", "-n", "2", "grep"}},
		{name: "cluster with separate value", in: []string{"-0n", "3", "rm"}, want: []string{"-0", "-n", "3", "rm"}},
		{name: "boolean flags", in: []string{"-t", "-0"}, want: []string{"-t", "-0"}},
		{name: "stops at command", in: []string{"-t", "echo", "-n1"}, want: []string{"-t", "echo", "-n1"}},
		{name: "stops at separator", in: []string{"--", "-n1", "echo"}, want: []string{"--", "-n1", "echo"}},
		{name: "negative separate", in: []string{"-n", "-1", "echo"}, wantErr: "positive integer"},
		{name: "negative attached", in: []string{"-n-1", "echo"}, wantErr: "positive integer"},
		{name: "zero", in: []string{"-n0", "echo"}, wantErr: "positive integer"},
		{name: "non numeric", in: []string{"-n", "echo"}, wantErr: "positive integer"},
		{name: "missing value", in: []string{"-n"}, wantErr: "requires an argument"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := normalizeXargsArgs(tt.in)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRecoverHandler_ConvertsPanicToError(t *testing.T) {
	t.Parallel()
	h := recoverHandler()(func(context.Context, []string) error {
		panic("boom")
	})
	err := h(t.Context(), []string{"x"})
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want error containing panic value", err)
	}
}

func TestRecoverHandler_PassesThrough(t *testing.T) {
	t.Parallel()
	want := errors.New("normal failure")
	h := recoverHandler()(func(context.Context, []string) error { return want })
	if err := h(t.Context(), []string{"x"}); !errors.Is(err, want) {
		t.Fatalf("err = %v, want %v", err, want)
	}
}

func TestRecoverHandler_CatchesPipelineGoroutinePanic(t *testing.T) {
	t.Parallel()
	runner, err := interp.New(
		interp.StdIO(nil, io.Discard, io.Discard),
		interp.ExecHandler(recoverHandler()(func(_ context.Context, args []string) error {
			if len(args) > 0 && args[0] == "boom" {
				panic("boom")
			}
			return nil
		})),
	)
	if err != nil {
		t.Fatalf("interp.New: %v", err)
	}
	file, err := syntax.NewParser().Parse(strings.NewReader("true | boom | cat"), "")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	err = runner.Run(t.Context(), file)
	if err == nil || !strings.Contains(err.Error(), "command execution panic: boom") {
		t.Fatalf("err = %v, want recovered panic error", err)
	}
}

func TestXargsEchoHelper(t *testing.T) {
	if os.Getenv("ADMAGENT_XARGS_HELPER") != "1" {
		return
	}
	args := os.Args[1:]
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	fmt.Printf("arg:%s\n", strings.Join(args, ","))
	os.Exit(0)
}

func xargsHelperCommand(t *testing.T) string {
	t.Helper()
	t.Setenv("ADMAGENT_XARGS_HELPER", "1")
	quoted := "'" + strings.ReplaceAll(os.Args[0], "'", `'\''`) + "'"
	return quoted + " -test.run=^TestXargsEchoHelper$ --"
}

func TestRun_XargsAttachedNArgDoesNotCrash(t *testing.T) {
	if !useGoCoreUtils {
		t.Skip("Go coreutils are disabled on this platform")
	}
	helper := xargsHelperCommand(t)

	var stdout, stderr bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: `echo "a b" | xargs -n1 ` + helper + ` | cat`,
		Cwd:     t.TempDir(),
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v (stderr=%q)", err, stderr.String())
	}
	want := "arg:a\narg:b\n"
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want %q (stderr=%q)", got, want, stderr.String())
	}
}

func TestRun_XargsSeparateNArg(t *testing.T) {
	if !useGoCoreUtils {
		t.Skip("Go coreutils are disabled on this platform")
	}
	helper := xargsHelperCommand(t)

	var stdout, stderr bytes.Buffer
	err := Run(t.Context(), RunOptions{
		Command: `echo a | xargs -n 1 ` + helper,
		Cwd:     t.TempDir(),
		Stdout:  &stdout,
		Stderr:  &stderr,
	})
	if err != nil {
		t.Fatalf("Run returned error: %v (stderr=%q)", err, stderr.String())
	}
	if got := stdout.String(); got != "arg:a\n" {
		t.Fatalf("stdout = %q, want %q (stderr=%q)", got, "arg:a\n", stderr.String())
	}
}

func TestRun_XargsRejectsNonPositiveN(t *testing.T) {
	if !useGoCoreUtils {
		t.Skip("Go coreutils are disabled on this platform")
	}
	for _, flag := range []string{"-n -1", "-n0", "-n-1"} {
		t.Run(flag, func(t *testing.T) {
			var stderr bytes.Buffer
			err := Run(t.Context(), RunOptions{
				Command: "echo a | xargs " + flag + " echo | cat",
				Cwd:     t.TempDir(),
				Stderr:  &stderr,
			})
			if err == nil || !strings.Contains(err.Error(), "positive integer") {
				t.Fatalf("err = %v, want positive-integer error", err)
			}
		})
	}
}
