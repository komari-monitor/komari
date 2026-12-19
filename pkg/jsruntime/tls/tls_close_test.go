//go:build linux

package tlsmodule

import (
	"net"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"

	moejs "github.com/Calcium-Ion/moejs"
	"github.com/Calcium-Ion/moejs/engine"
	"github.com/komari-monitor/komari/pkg/jsruntime/events"
	"github.com/komari-monitor/komari/pkg/jsruntime/internal/bridge"
	"github.com/komari-monitor/komari/pkg/jsruntime/loop"
	"github.com/komari-monitor/komari/pkg/jsruntime/native"
	"github.com/komari-monitor/komari/pkg/jsruntime/require"
)

// blockedListener returns a loopback TCP listener with a one-connection
// backlog whose accept queue is already full, so any further dial blocks in
// connect() instead of completing. That keeps the TLS dial pending without
// touching the network.
func blockedListener(t *testing.T) (net.Listener, int) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socket: %v", err)
	}
	laddr := &syscall.SockaddrInet4{}
	copy(laddr.Addr[:], net.ParseIP("127.0.0.1").To4())
	if err := syscall.Bind(fd, laddr); err != nil {
		syscall.Close(fd)
		t.Fatalf("bind: %v", err)
	}
	if err := syscall.Listen(fd, 1); err != nil {
		syscall.Close(fd)
		t.Fatalf("listen: %v", err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		syscall.Close(fd)
		t.Fatalf("getsockname: %v", err)
	}
	port := sa.(*syscall.SockaddrInet4).Port
	file := os.NewFile(uintptr(fd), "tls-test-listener")
	listener, err := net.FileListener(file)
	_ = file.Close()
	if err != nil {
		t.Fatalf("file listener: %v", err)
	}
	address := listener.Addr().String()
	for i := 0; i < 16; i++ {
		conn, dialErr := net.DialTimeout("tcp", address, 300*time.Millisecond)
		if dialErr != nil {
			break
		}
		t.Cleanup(func() { _ = conn.Close() })
	}
	return listener, port
}

// TestTLSDialCancelledByRuntimeClose is the fix-2 regression test. Before the
// fix, tls.connect started its establish goroutine without registering the
// cancel function as a runtime resource, so Runtime.Close could not interrupt
// a pending dial and the goroutine stayed blocked until the full runtime
// timeout (30s in production). The fix registers cancel before starting the
// goroutine, so CloseResources cancels ctx and the dial returns immediately.
func TestTLSDialCancelledByRuntimeClose(t *testing.T) {
	listener, port := blockedListener(t)
	defer listener.Close()

	registry := require.NewRegistry()
	registry.RegisterNativeModule("events", events.Load)
	eventLoop := loop.NewEventLoop(loop.WithRegistry(registry))
	if err := eventLoop.Start(); err != nil {
		t.Fatalf("start event loop: %v", err)
	}
	defer eventLoop.Terminate()
	bridgeRuntime := bridge.New(eventLoop, 30*time.Second)
	module := New(bridgeRuntime, nil)

	// connect touches VM state, so it runs on the loop goroutine. The dial is
	// blocked in the background establish goroutine.
	if !eventLoop.RunOnLoop(func(vm *moejs.Runtime) {
		options := vm.Realm().NewObject()
		if err := native.Set(vm, options, "host", "127.0.0.1"); err != nil {
			panic(err)
		}
		if err := native.Set(vm, options, "port", port); err != nil {
			panic(err)
		}
		_ = module.connect(vm, []moejs.Value{engine.ObjectValue(options)})
	}) {
		t.Fatal("event loop is not running")
	}
	// Give the establish goroutine time to start and block in DialContext.
	time.Sleep(200 * time.Millisecond)

	baseline := runtime.NumGoroutine()
	// Mirror Runtime.Close()'s host-resource phase: cancelling the pending
	// dial must make establish return promptly instead of waiting 30s.
	bridgeRuntime.CloseResources()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine() < baseline {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("TLS dial goroutine still blocked after CloseResources: dial was not cancelled (would linger until the 30s timeout)")
}
