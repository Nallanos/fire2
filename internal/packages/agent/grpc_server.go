package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"sync"

	agentv1 "github/nallanos/fire2/gen/agent/v1"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// AgentGRPCServer adapts AgentService to the AgentService proto: it turns the
// stream's messages into the service's inputs, and its outputs into messages.
type AgentGRPCServer struct {
	agentv1.UnimplementedAgentServiceServer
	service *AgentService
}

func NewAgentGRPCServer(service *AgentService) *AgentGRPCServer {
	return &AgentGRPCServer{service: service}
}

// Exec runs one command. The protocol: the client's first message is a start;
// the ones after it are stdin chunks, until the client stops sending. The
// agent answers with stdout and stderr chunks as the command writes them, then
// a last message with the exit code, and returns.
func (s *AgentGRPCServer) Exec(stream grpc.BidiStreamingServer[agentv1.ExecInput, agentv1.ExecOutput]) error {
	first, err := stream.Recv()
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	start := first.GetStart()
	if start == nil {
		return status.Error(codes.InvalidArgument, "the first message must be a start")
	}
	env, err := toEnv(start.GetEnv())
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	// The command's own context: cancelled with the stream, or by us if the
	// client breaks the protocol.
	ctx, cancel := context.WithCancel(stream.Context())
	defer cancel()

	// The command's stdin is the read end of a pipe, fed by pumpStdin. As an
	// *os.File, os/exec hands it to the process as is: no goroutine of its
	// own waits on it, so the command can end while the client is still
	// connected and has not closed its side.
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	defer stdinR.Close()

	protocolErr := make(chan error, 1)
	go pumpStdin(stream, stdinW, cancel, protocolErr)

	sender := &outputSender{stream: stream}
	res, err := s.service.ExecStart(ctx, ExecStartInput{
		commandContext: commandContext{
			Args: start.GetArgs(),
			Env:  env,
			Cwd:  start.GetCwd(),
		},
		stdin: stdinR,
		execOutput: ExecOutput{
			stdout: &streamWriter{sender: sender, wrap: wrapStdout},
			stderr: &streamWriter{sender: sender, wrap: wrapStderr},
		},
	})

	select {
	case perr := <-protocolErr:
		return perr // the client broke the protocol: that is the answer, not the exit code of the command we killed
	default:
	}
	if err != nil {
		return toStatus(err)
	}
	return sender.send(&agentv1.ExecOutput{
		Output: &agentv1.ExecOutput_ExitCode{ExitCode: int32(res.exit)},
	})
}

// pumpStdin copies the client's stdin chunks into w until the client stops
// sending (io.EOF), which gives the command its end of input. A message that
// is not stdin breaks the protocol: it kills the command (cancel) and is
// reported through protocolErr.
func pumpStdin(stream grpc.BidiStreamingServer[agentv1.ExecInput, agentv1.ExecOutput], w *os.File, cancel context.CancelFunc, protocolErr chan<- error) {
	defer w.Close()
	for {
		msg, err := stream.Recv()
		if err != nil {
			// io.EOF: the client is done sending. Anything else: the stream
			// is gone, and its context cancels the command.
			return
		}
		stdin, ok := msg.GetInput().(*agentv1.ExecInput_Stdin)
		if !ok {
			protocolErr <- status.Error(codes.InvalidArgument, "only stdin messages may follow the start")
			cancel()
			return
		}
		if _, err := w.Write(stdin.Stdin); err != nil {
			return // the command is gone, and so is the read end
		}
	}
}

// outputSender serializes the Sends on the stream: os/exec copies stdout and
// stderr from two goroutines, and a stream does not support concurrent Sends.
type outputSender struct {
	mu     sync.Mutex
	stream grpc.BidiStreamingServer[agentv1.ExecInput, agentv1.ExecOutput]
}

func (o *outputSender) send(out *agentv1.ExecOutput) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stream.Send(out)
}

// streamWriter is an io.Writer that sends what it is given as one message of
// the kind wrap builds (stdout or stderr).
type streamWriter struct {
	sender *outputSender
	wrap   func([]byte) *agentv1.ExecOutput
}

func (w *streamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	// p is the caller's buffer, reused as soon as Write returns: the message
	// gets its own copy.
	if err := w.sender.send(w.wrap(bytes.Clone(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}

func wrapStdout(b []byte) *agentv1.ExecOutput {
	return &agentv1.ExecOutput{Output: &agentv1.ExecOutput_Stdout{Stdout: b}}
}

func wrapStderr(b []byte) *agentv1.ExecOutput {
	return &agentv1.ExecOutput{Output: &agentv1.ExecOutput_Stderr{Stderr: b}}
}

// toEnv turns the proto's map into the "KEY=value" list of exec.Cmd.Env.
func toEnv(m map[string]string) ([]string, error) {
	env := make([]string, 0, len(m))
	for k, v := range m {
		if k == "" || strings.Contains(k, "=") {
			return nil, fmt.Errorf("invalid environment variable name %q", k)
		}
		env = append(env, k+"="+v)
	}
	return env, nil
}

// toStatus maps the service's errors to gRPC codes: a request that names
// something that does not exist is the client's to fix, the rest is ours.
func toStatus(err error) error {
	switch {
	case errors.Is(err, ErrInvalidCommand),
		errors.Is(err, ErrInvalidCwd),
		errors.Is(err, fs.ErrNotExist),
		errors.Is(err, exec.ErrNotFound):
		return status.Error(codes.InvalidArgument, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}
