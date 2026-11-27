package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
)

type AgentService struct {
}

type commandContext struct {
	Args []string
	Env  []string
	Cwd  string
}

type ExecStartInput struct {
	commandContext commandContext
	stdin          io.Reader // nil: the command reads nothing (/dev/null)
	execOutput     ExecOutput
}

type ExecOutput struct {
	stdout io.Writer
	stderr io.Writer
	exit   int
}

func NewAgentService() *AgentService {
	return &AgentService{}
}

func (s *AgentService) createCommandContext(ctx context.Context, cmdCtx commandContext, execOutput ExecOutput) (*exec.Cmd, error) {
	if cmdCtx.Cwd == "" {
		cmdCtx.Cwd = defaultDir
	}
	if err := CheckInputCommandContext(cmdCtx); err != nil {
		return nil, err
	}
	env := os.Environ()
	env = append(env, cmdCtx.Env...)
	cmd := exec.CommandContext(ctx, cmdCtx.Args[0], cmdCtx.Args[1:]...)
	cmd.Env = env
	cmd.Dir = cmdCtx.Cwd
	cmd.Stdout = execOutput.stdout
	cmd.Stderr = execOutput.stderr

	return cmd, nil
}

func (s *AgentService) ExecStart(ctx context.Context, in ExecStartInput) (ExecOutput, error) {
	cmd, err := s.createCommandContext(ctx, in.commandContext, in.execOutput)
	if err != nil {
		return ExecOutput{}, err
	}
	cmd.Stdin = in.stdin
	exit := 0
	if err := cmd.Run(); err != nil {
		// A command that ran and exited non-zero is a result, not a failure.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return ExecOutput{}, err
		}
		exit = exitErr.ExitCode()
	}
	return ExecOutput{
		stdout: in.execOutput.stdout,
		stderr: in.execOutput.stderr,
		exit:   exit,
	}, nil
}
