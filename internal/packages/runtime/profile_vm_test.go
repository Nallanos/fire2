// TestProfileVM (opt-in, needs /dev/kvm, a kernel and a rootfs image with the agent as init): spawns a VM with the real fire2-shim and runtime.Client (as the worker does)
// and times spawn → running (50 ms poll like waitRunning, and a 2 ms poll for the true time),
// then runtime.Client.Exec (per step) against a direct gRPC exec on the vsock UDS.
package runtime

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	agentv1 "github/nallanos/fire2/gen/agent/v1"
	orchestratorv1 "github/nallanos/fire2/gen/orchestrator/v1"
	"github/nallanos/fire2/internal/timing"
)

func pct(d []time.Duration, p float64) time.Duration {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	return d[int(float64(len(d)-1)*p)]
}
func stat(name string, d []time.Duration) {
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	fmt.Printf("%-34s n=%-3d min=%-9s p50=%-9s p95=%-9s max=%s\n", name, len(d),
		d[0].Round(10*time.Microsecond), pct(d, .5).Round(10*time.Microsecond), pct(d, .95).Round(10*time.Microsecond), d[len(d)-1].Round(10*time.Microsecond))
}

func directExec(sock string, fresh bool, conn **grpc.ClientConn) (time.Duration, error) {
	t0 := time.Now()
	dial := func(ctx context.Context, addr string) (net.Conn, error) {
		c, err := net.Dial("unix", addr)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(c, "CONNECT 1024\n")
		buf := make([]byte, 1)
		var line strings.Builder
		for buf[0] != '\n' {
			if _, err := io.ReadFull(c, buf); err != nil {
				return nil, err
			}
			line.WriteByte(buf[0])
		}
		return c, nil
	}
	if fresh || *conn == nil {
		cc, err := grpc.NewClient("passthrough:///"+sock, grpc.WithContextDialer(dial), grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return 0, err
		}
		*conn = cc
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := agentv1.NewAgentServiceClient(*conn).Exec(ctx)
	if err != nil {
		return 0, err
	}
	_ = st.Send(&agentv1.ExecInput{Input: &agentv1.ExecInput_Start{Start: &agentv1.ExecStart{Args: []string{"true"}}}})
	_ = st.CloseSend()
	for {
		o, err := st.Recv()
		if err != nil {
			return 0, err
		}
		if _, ok := o.Output.(*agentv1.ExecOutput_ExitCode); ok {
			break
		}
	}
	d := time.Since(t0)
	if fresh {
		(*conn).Close()
		*conn = nil
	}
	return d, nil
}

func TestProfileVM(t *testing.T) {
	cfg := os.Getenv("FIRE2_PROFILE_VM") // "<shim>,<firecracker>,<kernel>,<rootfs image>"
	if cfg == "" {
		t.Skip("set FIRE2_PROFILE_VM=<shim>,<firecracker>,<kernel>,<image> to profile a real VM")
	}
	parts := strings.Split(cfg, ",")
	shimBin, fcBin, kernel, image := parts[0], parts[1], parts[2], parts[3]
	vms := 3
	base := t.TempDir()
	t.Setenv("FIRECRACKER_SANDBOX_DIR", base)

	var spawnD, run50, runTrue, agentReady []time.Duration
	var rtExec, direct, directFresh []time.Duration
	stepD := map[string][]time.Duration{}

	for i := 0; i < vms; i++ {
		id := uuid.NewString()
		c, err := NewClient(id)
		if err != nil {
			t.Fatal(err)
		}
		disk := filepath.Join(c.Dir, "rootfs.ext4")
		if out, err := exec.Command("cp", "--sparse=always", image, disk).CombinedOutput(); err != nil {
			t.Fatal(err, string(out))
		}
		t0 := time.Now()
		err = c.Spawn(SpawnRequest{unconfined: true,
			ShimPath:        shimBin,
			FirecrackerPath: fcBin,
			KernelPath:      kernel,
			RootDrivePath:   disk,
			VcpuCount:       1, MemSizeMib: 256,
			BootArgs: "console=ttyS0 reboot=k panic=1 pci=off init=/usr/local/bin/fire2-agent",
		})
		if err != nil {
			t.Fatal(err)
		}
		spawnD = append(spawnD, time.Since(t0))
		// true time to Running, 2 ms poll
		var tr time.Duration
		for {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			st, err := c.State(ctx)
			cancel()
			if err == nil && st == orchestratorv1.SandboxState_SANDBOX_STATE_RUNNING {
				tr = time.Since(t0)
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		runTrue = append(runTrue, tr)
		run50 = append(run50, (tr+50*time.Millisecond-1)/(50*time.Millisecond)*(50*time.Millisecond)) // what a 50 ms tick reports (grid from spawn return)
		// agent ready: first successful runtime Exec
		for {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_, err := c.Exec(ctx, ExecRequest{Argv: []string{"true"}})
			cancel()
			if err == nil {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		agentReady = append(agentReady, time.Since(t0))
		time.Sleep(1500 * time.Millisecond)
		sock := filepath.Join(c.Dir, "exec.sock")
		var conn *grpc.ClientConn
		for j := 0; j < 40; j++ {
			rec := timing.New()
			ctx := timing.NewContext(context.Background(), rec)
			t1 := time.Now()
			if _, err := c.Exec(ctx, ExecRequest{Argv: []string{"true"}}); err != nil {
				t.Fatal(err)
			}
			rtExec = append(rtExec, time.Since(t1))
			for _, s := range rec.Steps() {
				stepD[s.Name] = append(stepD[s.Name], s.Dur)
			}
			d, err := directExec(sock, false, &conn)
			if err != nil {
				t.Fatal(err)
			}
			direct = append(direct, d)
			d, err = directExec(sock, true, &conn)
			if err != nil {
				t.Fatal(err)
			}
			directFresh = append(directFresh, d)
		}
		if conn != nil {
			conn.Close()
		}
		t2 := time.Now()
		_ = c.Stop()
		fmt.Printf("vm %d stop %s\n", i, time.Since(t2).Round(time.Millisecond))
	}
	stat("shim spawn (Spawn returns)", spawnD)
	stat("spawn start -> state Running (true)", runTrue)
	stat("  as seen by a 50ms tick", run50)
	stat("spawn start -> first exec ok", agentReady)
	stat("runtime.Client.Exec (conn/call)", rtExec)
	stat("direct gRPC, reused conn", direct)
	stat("direct gRPC, fresh conn per call", directFresh)
	var names []string
	for n := range stepD {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		stat("  step "+n, stepD[n])
	}
}
