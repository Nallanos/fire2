package worker

import (
	"context"
	"log/slog"
	"path"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	"github/nallanos/fire2/internal/timing"
)

// serverTimingKey is the trailer that carries the handler's steps back to the
// orchestrator, which folds them into its own Server-Timing (see
// orchestrator.timedCall).
const serverTimingKey = "server-timing"

// slowCallThreshold is when a call is logged at info level instead of debug.
// Creating and removing a sandbox are always logged at info level: they are
// rare, and what they cost is what an operator looks for.
const slowCallThreshold = 250 * time.Millisecond

// TimingInterceptor is a unary server interceptor that puts a timing.Recorder
// in the handler's context, so the layers below (sandboxmgr, runtime) can record
// their steps, then sends the steps to the caller in the "server-timing" trailer
// and to the log.
func TimingInterceptor(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	rec := timing.New()
	resp, err := handler(timing.NewContext(ctx, rec), req)
	_ = grpc.SetTrailer(ctx, metadata.Pairs(serverTimingKey, rec.Header()))

	method := path.Base(info.FullMethod)
	level := slog.LevelDebug
	if rec.Total() > slowCallThreshold || method == "CreateSandbox" || method == "RemoveSandbox" {
		level = slog.LevelInfo
	}
	if slog.Default().Enabled(ctx, level) {
		attrs := append([]any{"method", method}, rec.LogAttrs()...)
		if err != nil {
			attrs = append(attrs, "err", err.Error())
		}
		slog.Log(ctx, level, "worker call timing", attrs...)
	}
	return resp, err
}
