package shim

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCopyConsoleKeepsTheStartAndDropsTheRest(t *testing.T) {
	var out bytes.Buffer
	in := strings.NewReader(strings.Repeat("x", 1000))
	copyConsole(in, &out, 100)
	got := out.String()
	if !strings.HasPrefix(got, strings.Repeat("x", 100)+"\n[fire2-shim: console output truncated") || strings.Count(got, "x") != 100 {
		t.Errorf("log = %q", got)
	}
}

func TestCopyConsoleUnderTheCapIsVerbatim(t *testing.T) {
	var out bytes.Buffer
	copyConsole(strings.NewReader("hello\nworld\n"), &out, 100)
	if out.String() != "hello\nworld\n" {
		t.Errorf("log = %q", out.String())
	}
}

type failingWriter struct{ n int }

func (f *failingWriter) Write(p []byte) (int, error) {
	f.n++
	return 0, errors.New("no space left on device")
}

// A log that cannot be written must not stop the reading: Firecracker would
// block on a full pipe.
func TestCopyConsoleDrainsWhenTheLogFails(t *testing.T) {
	w := &failingWriter{}
	r, pw, _ := os.Pipe()
	done := make(chan struct{})
	go func() { copyConsole(r, w, 1<<20); close(done) }()
	chunk := bytes.Repeat([]byte("y"), 64<<10)
	for range 200 { // 12 MiB, far more than a pipe holds
		if _, err := pw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	pw.Close()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("copyConsole stopped reading")
	}
	if w.n != 1 {
		t.Errorf("writes after the first failure: %d", w.n)
	}
}

// A VM that floods its console: firecracker.log stops at the cap, the VM runs.
func TestFloodedConsoleIsCapped(t *testing.T) {
	h, dir := spawn(t, "flood")
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "fc.pid")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake firecracker never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Serving the API means the flood was fully read: nothing blocked it.
	api := filepath.Join(dir, APISocket)
	for {
		if _, err := os.Stat(api); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("firecracker blocked on its console: its API never came up")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := h.Stop(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, VMLogFile))
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() > consoleCap+200 || st.Size() < consoleCap {
		t.Errorf("firecracker.log = %d bytes, want about the cap %d", st.Size(), consoleCap)
	}
}

type panickingWriter struct{}

func (panickingWriter) Write(p []byte) (int, error) { panic("log writer broke") }

// A panic while copying must not leave the pipe unread: Firecracker would
// block once it is full.
func TestCopyConsoleDrainsAfterAPanic(t *testing.T) {
	r, pw, _ := os.Pipe()
	done := make(chan struct{})
	go func() { copyConsole(r, panickingWriter{}, 1<<20); close(done) }()
	chunk := bytes.Repeat([]byte("z"), 64<<10)
	wrote := make(chan error, 1)
	go func() {
		for range 64 { // 4 MiB, far more than a pipe holds
			if _, err := pw.Write(chunk); err != nil {
				wrote <- err
				return
			}
		}
		wrote <- pw.Close()
	}()
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the writer is blocked: nobody drains the pipe after the panic")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("copyConsole did not return after EOF")
	}
}
