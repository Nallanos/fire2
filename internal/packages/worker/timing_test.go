package worker

import (
	"context"
	"net"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	workerv1 "github/nallanos/fire2/gen/worker/v1"
	"github/nallanos/fire2/internal/timing"
)

type timedWorker struct {
	workerv1.UnimplementedWorkerServiceServer
}

func (timedWorker) GetWorkerInfo(ctx context.Context, _ *workerv1.GetWorkerInfoRequest) (*workerv1.GetWorkerInfoResponse, error) {
	timing.FromContext(ctx).Mark("inside")
	return &workerv1.GetWorkerInfoResponse{}, nil
}

// The interceptor puts a recorder in the handler's context and sends its steps
// back in the trailer.
func TestTimingInterceptorSendsTheStepsInTheTrailer(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(TimingInterceptor))
	workerv1.RegisterWorkerServiceServer(srv, timedWorker{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	var trailer metadata.MD
	_, err = workerv1.NewWorkerServiceClient(conn).GetWorkerInfo(context.Background(), &workerv1.GetWorkerInfoRequest{}, grpc.Trailer(&trailer))
	if err != nil {
		t.Fatal(err)
	}
	vals := trailer.Get(serverTimingKey)
	if len(vals) != 1 || !strings.HasPrefix(vals[0], "inside;dur=") || !strings.Contains(vals[0], "total;dur=") {
		t.Fatalf("trailer = %v", vals)
	}
}
