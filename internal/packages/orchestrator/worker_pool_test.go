package orchestrator

import (
	"context"
	"net"
	"sort"
	"strconv"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"

	workerv1 "github/nallanos/fire2/gen/worker/v1"
	"github/nallanos/fire2/internal/testutil"
)

// delayProxy forwards TCP connections to target, holding every chunk for oneWay
// in each direction: a link whose round trip takes 2*oneWay. It also holds a new
// connection for one round trip before relaying anything, which stands for the
// TCP handshake (the kernel completes that one locally, so it would be free).
func delayProxy(t *testing.T, target string, oneWay time.Duration) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lis.Close() })
	pipe := func(dst, src net.Conn) {
		type chunk struct {
			b  []byte
			at time.Time
		}
		ch := make(chan chunk, 1024)
		go func() {
			defer close(ch)
			buf := make([]byte, 32<<10)
			for {
				n, err := src.Read(buf)
				if n > 0 {
					ch <- chunk{append([]byte(nil), buf[:n]...), time.Now().Add(oneWay)}
				}
				if err != nil {
					return
				}
			}
		}()
		for c := range ch {
			time.Sleep(time.Until(c.at))
			if _, err := dst.Write(c.b); err != nil {
				break
			}
		}
		dst.Close()
		src.Close()
	}
	go func() {
		for {
			in, err := lis.Accept()
			if err != nil {
				return
			}
			time.Sleep(2 * oneWay)
			out, err := net.Dial("tcp", target)
			if err != nil {
				in.Close()
				continue
			}
			go pipe(out, in)
			go pipe(in, out)
		}
	}()
	return lis.Addr().String()
}

func execFake() *testutil.FakeWorkerServer {
	f := testutil.NewFakeWorkerServer(10, 10)
	f.ExecFunc = func(*workerv1.ExecInSandboxRequest) (*workerv1.ExecInSandboxResponse, error) {
		return &workerv1.ExecInSandboxResponse{}, nil
	}
	return f
}

func median(d []time.Duration) time.Duration {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[len(d)/2]
}

// A pooled connection pays the TCP and HTTP/2 handshakes once; a connection per
// call pays them every time. Over a link with a 80 ms round trip the difference
// is the two extra round trips, which is what an exec lost to it.
func TestWorkerClientPoolSavesTheHandshakeRoundTrips(t *testing.T) {
	const oneWay = 40 * time.Millisecond
	host, port := execFake().StartServer(t)
	proxy := delayProxy(t, net.JoinHostPort(host, strconv.Itoa(port)), oneWay)
	t.Cleanup(workerPool.closeAll)
	ctx := context.Background()
	req := &workerv1.ExecInSandboxRequest{SandboxId: "x", Argv: []string{"true"}}

	var fresh, pooled []time.Duration
	for i := 0; i < 5; i++ {
		t0 := time.Now()
		c, err := NewClient(ctx, proxy)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, req); err != nil {
			t.Fatal(err)
		}
		c.Close()
		fresh = append(fresh, time.Since(t0))
	}
	for i := 0; i < 6; i++ {
		t0 := time.Now()
		c, err := WorkerClient(ctx, proxy)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := c.Exec(ctx, req); err != nil {
			t.Fatal(err)
		}
		c.Close() // a no-op for a pooled client
		if i > 0 {
			pooled = append(pooled, time.Since(t0)) // the first call connects
		}
	}
	f, p := median(fresh), median(pooled)
	t.Logf("RTT 80ms: connection per call p50=%s, pooled p50=%s", f.Round(time.Millisecond), p.Round(time.Millisecond))
	if p > f-100*time.Millisecond {
		t.Errorf("pooled call %s, fresh %s: want at least 100ms less", p, f)
	}
}

func TestWorkerClientSharesOneConnectionPerAddress(t *testing.T) {
	var pool clientPool
	t.Cleanup(pool.closeAll)
	a1, _ := pool.get("127.0.0.1:1")
	a2, _ := pool.get("127.0.0.1:1")
	b, _ := pool.get("127.0.0.1:2")
	if a1 != a2 || a1 == b {
		t.Fatalf("want one client per address: %p %p %p", a1, a2, b)
	}
	if err := a1.Close(); err != nil {
		t.Fatal(err)
	}
	if st := a1.conn.GetState(); st == connectivity.Shutdown {
		t.Fatal("Close on a pooled client closed the shared connection")
	}
}

// A worker that was down and is back at the same address must be reachable on
// the next call, not after gRPC's reconnection backoff.
func TestWorkerClientReconnectsToAWorkerThatCameBack(t *testing.T) {
	var pool clientPool
	t.Cleanup(pool.closeAll)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	lis.Close() // nobody listens: the first calls fail

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, _ := pool.get(addr)
	if _, err := c.GetWorkerInfo(ctx, &workerv1.GetWorkerInfoRequest{}); err == nil {
		t.Fatal("call to a closed port succeeded")
	}

	// The worker comes back on the same port.
	lis2, err := net.Listen("tcp", addr)
	if err != nil {
		t.Skipf("port taken meanwhile: %v", err)
	}
	srv := grpc.NewServer()
	workerv1.RegisterWorkerServiceServer(srv, testutil.NewFakeWorkerServer(10, 10))
	go func() { _ = srv.Serve(lis2) }()
	t.Cleanup(srv.Stop)

	c2, _ := pool.get(addr)
	if _, err := c2.GetWorkerInfo(ctx, &workerv1.GetWorkerInfoRequest{}); err != nil {
		t.Fatalf("call after the worker came back: %v", err)
	}
}
