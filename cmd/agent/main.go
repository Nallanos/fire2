package main

import (
	agentv1 "github/nallanos/fire2/gen/agent/v1"
	"github/nallanos/fire2/internal/packages/agent"
	"log/slog"
	"os"

	"github.com/mdlayher/vsock"
	"google.golang.org/grpc"
)

const vsockPort = 1024 // The vsock port to listen on. This is the same port that the host uses to connect to the agent.

func main() {
	if shouldRunAsInit(os.Getpid(), os.Getenv) {
		runInit()
	}
	serve()
}

func serve() {
	listener, err := vsock.Listen(vsockPort, nil)
	if err != nil {
		slog.Error("failed to listen on vsock", "error", err)
		os.Exit(1)
	}

	slog.Info("listening on vsock", "listener", listener.Addr())

	service := agent.NewAgentService()
	server := agent.NewAgentGRPCServer(service)

	grpcServer := grpc.NewServer()
	agentv1.RegisterAgentServiceServer(grpcServer, server)

	err = grpcServer.Serve(listener)
	if err != nil {
		slog.Error("failed to serve on vsock", "error", err)
		os.Exit(1)
	}
}
