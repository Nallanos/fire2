package orchestrator

import (
	"context"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

// Why the connections to workers are shared.
//
// A fresh gRPC connection costs three round trips before a call's answer is
// back: the TCP handshake, the HTTP/2 preface (the channel is ready once the
// server's SETTINGS arrived), then the call itself. The workers are on another
// continent from the orchestrator (about 85 ms away), so opening a connection
// per call made every exec, list and create step pay 2 round trips (~170 ms) for
// nothing. A pooled connection pays them once.
const (
	// poolConnectTimeout bounds one connection attempt, so a worker that drops
	// packets does not keep a connection attempt for gRPC's default 20 s.
	poolConnectTimeout = 5 * time.Second
	// poolMaxBackoff is the longest gRPC waits between two connection attempts
	// to a worker it could not reach; its default is two minutes, which would keep
	// a restarted worker out of reach long after it is back.
	poolMaxBackoff = 2 * time.Second
	// poolIdleAfter is how long a connection no call used is kept before it is
	// closed (workers that restarted get a new port, so their old address is
	// never used again).
	poolIdleAfter = 10 * time.Minute
)

type pooledConn struct {
	client   *Client
	lastUsed time.Time
}

// clientPool shares one gRPC connection per worker address. The zero value is
// ready to use.
type clientPool struct {
	mu    sync.Mutex
	conns map[string]*pooledConn
}

// workerPool is the process-wide pool of the connections to workers.
var workerPool clientPool

// WorkerClient returns the shared client of the worker at address. Its Close is
// a no-op, so the callers' `defer client.Close()` stays correct. gRPC reconnects
// a lost connection by itself on the next call; one that is failing to
// reconnect (its worker is down) is replaced here, so a worker that came back is
// tried at once, not after gRPC's backoff.
func WorkerClient(ctx context.Context, address string) (*Client, error) {
	return workerPool.get(address)
}

func (p *clientPool) get(address string) (*Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := time.Now()
	for addr, pc := range p.conns {
		if addr != address && now.Sub(pc.lastUsed) > poolIdleAfter {
			_ = pc.client.conn.Close()
			delete(p.conns, addr)
		}
	}

	if pc, ok := p.conns[address]; ok {
		switch pc.client.conn.GetState() {
		case connectivity.TransientFailure, connectivity.Shutdown:
			_ = pc.client.conn.Close()
			delete(p.conns, address)
		default:
			pc.lastUsed = now
			return pc.client, nil
		}
	}

	conn, err := grpc.NewClient(address,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(grpc.ConnectParams{
			Backoff: backoff.Config{
				BaseDelay:  100 * time.Millisecond,
				Multiplier: 1.6,
				Jitter:     0.2,
				MaxDelay:   poolMaxBackoff,
			},
			MinConnectTimeout: poolConnectTimeout,
		}),
	)
	if err != nil {
		return nil, err
	}
	c := newClient(conn)
	c.pooled = true
	if p.conns == nil {
		p.conns = make(map[string]*pooledConn)
	}
	p.conns[address] = &pooledConn{client: c, lastUsed: now}
	return c, nil
}

// closeAll closes every pooled connection. For tests.
func (p *clientPool) closeAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for addr, pc := range p.conns {
		_ = pc.client.conn.Close()
		delete(p.conns, addr)
	}
}
