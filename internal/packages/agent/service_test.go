package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
)

// run executes cc through the service and returns what the command wrote on
// each stream, plus ExecStart's own results.
func run(t *testing.T, cc commandContext) (stdout, stderr string, res ExecOutput, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	res, err = NewAgentService().ExecStart(context.Background(), ExecStartInput{
		commandContext: cc,
		execOutput:     ExecOutput{stdout: &out, stderr: &errOut},
	})
	return out.String(), errOut.String(), res, err
}

func TestExecWritesToStdoutAndExitsZero(t *testing.T) {
	stdout, stderr, res, err := run(t, commandContext{
		Args: []string{"echo", "hello"},
		Cwd:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("ExecStart: %v", err)
	}
	if stdout != "hello\n" {
		t.Errorf("stdout = %q, want %q", stdout, "hello\n")
	}
	if stderr != "" {
		t.Errorf("stderr = %q, want empty", stderr)
	}
	if res.exit != 0 {
		t.Errorf("exit = %d, want 0", res.exit)
	}
}

// A command that ran and exited non-zero is a result: its code is returned
// and the error is nil. Only a command that could not run is an error.
func TestExecReturnsANonZeroExitCodeWithoutError(t *testing.T) {
	stdout, stderr, res, err := run(t, commandContext{
		Args: []string{"sh", "-c", "echo oops >&2; exit 3"},
		Cwd:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("ExecStart: %v, want nil for a command that ran", err)
	}
	if res.exit != 3 {
		t.Errorf("exit = %d, want 3", res.exit)
	}
	if stderr != "oops\n" {
		t.Errorf("stderr = %q, want %q", stderr, "oops\n")
	}
	if stdout != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
}

func TestExecPassesTheEnvironmentToTheCommand(t *testing.T) {
	stdout, _, _, err := run(t, commandContext{
		Args: []string{"sh", "-c", "echo $FIRE_TEST_VAR"},
		Env:  []string{"FIRE_TEST_VAR=bar"},
		Cwd:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("ExecStart: %v", err)
	}
	if stdout != "bar\n" {
		t.Errorf("stdout = %q, want %q", stdout, "bar\n")
	}
}

// The environment is the command's own: the agent's must stay untouched, or
// one Exec would leak into the next.
func TestExecDoesNotChangeTheAgentsEnvironment(t *testing.T) {
	_, _, _, err := run(t, commandContext{
		Args: []string{"true"},
		Env:  []string{"FIRE_TEST_LEAK=1"},
		Cwd:  t.TempDir(),
	})
	if err != nil {
		t.Fatalf("ExecStart: %v", err)
	}
	if v, ok := os.LookupEnv("FIRE_TEST_LEAK"); ok {
		t.Errorf("FIRE_TEST_LEAK = %q in the agent's environment, want unset", v)
	}
}

func TestExecRunsInTheGivenCwd(t *testing.T) {
	dir := t.TempDir()
	stdout, _, _, err := run(t, commandContext{Args: []string{"pwd"}, Cwd: dir})
	if err != nil {
		t.Fatalf("ExecStart: %v", err)
	}
	// pwd may print a symlink-resolved path (macOS /var -> /private/var).
	if got := strings.TrimSpace(stdout); !strings.HasSuffix(got, dir) && !strings.HasSuffix(dir, got) {
		t.Errorf("pwd = %q, want %q", got, dir)
	}
}

// An empty cwd means defaultDir. That directory may not exist on the machine
// running the test: the default was still applied if the error names it.
func TestExecAnEmptyCwdFallsBackToTheDefaultDir(t *testing.T) {
	stdout, _, _, err := run(t, commandContext{Args: []string{"pwd"}})
	if _, statErr := os.Stat(defaultDir); statErr != nil {
		if err == nil || !strings.Contains(err.Error(), defaultDir) {
			t.Fatalf("err = %v, want an error about %s (the default dir is missing here)", err, defaultDir)
		}
		return
	}
	if err != nil {
		t.Fatalf("ExecStart: %v", err)
	}
	if got := strings.TrimSpace(stdout); got != defaultDir {
		t.Errorf("pwd = %q, want %q", got, defaultDir)
	}
}

func TestExecRefusesAnEmptyCommand(t *testing.T) {
	for name, args := range map[string][]string{"nil": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := run(t, commandContext{Args: args, Cwd: t.TempDir()})
			if !errors.Is(err, ErrInvalidCommand) {
				t.Errorf("err = %v, want ErrInvalidCommand", err)
			}
		})
	}
}

// A program that cannot start is a real error, unlike one that exits non-zero.
func TestExecReturnsAnErrorWhenTheProgramIsNotFound(t *testing.T) {
	_, _, _, err := run(t, commandContext{
		Args: []string{"fire-test-no-such-program"},
		Cwd:  t.TempDir(),
	})
	if err == nil {
		t.Fatal("ExecStart: nil error for a program that does not exist")
	}
}

func TestExecRefusesACwdThatDoesNotExist(t *testing.T) {
	_, _, _, err := run(t, commandContext{
		Args: []string{"echo", "hello"},
		Cwd:  "/fire-test-no-such-dir",
	})
	if err == nil {
		t.Fatal("ExecStart: nil error for a cwd that does not exist")
	}
}
