package net

import (
	"net"
	"strconv"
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

// TestNetReaderUnblocksAfterLoopStopAndResourceClose is the OBS-1 regression
// test. The socket reader goroutine posts one delivery task per chunk via
// RunOnLoop and then waits for that task to run. RunOnLoop accepts a task
// unless the loop was already terminated, but a stopped loop never runs the
// queued task: Runtime.Close closes host resources first and terminates the
// loop afterwards, so a chunk read just before the close stays queued forever
// and delivered is never closed. Before the fix the reader deadlocks on
// <-delivered, readerDone never closes (DetachSocket would hang with it) and
// the goroutine leaks. The fix selects the delivery wait against the socket
// close channel, which closeSocket closes; registering closeSocket as the
// socket resource makes Runtime.Close reach it too.
func TestNetReaderUnblocksAfterLoopStopAndResourceClose(t *testing.T) {
	eventLoop := loop.NewEventLoop()
	if err := eventLoop.Start(); err != nil {
		t.Fatalf("start event loop: %v", err)
	}
	defer eventLoop.Terminate()
	bridgeRuntime := bridge.New(eventLoop, 5*time.Second)
	module := New(bridgeRuntime, false)

	clientConn, serverConn := net.Pipe()
	t.Cleanup(func() {
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	// AttachSocket touches VM state, so it must run on the event-loop
	// goroutine like every other host entry point.
	var socket *engine.Object
	attached := make(chan bool, 1)
	if !eventLoop.RunOnLoop(func(vm *moejs.Runtime) {
		socket = vm.Realm().NewObject()
		attached <- module.AttachSocket(vm, socket, serverConn, nil)
	}) {
		t.Fatal("event loop is not running")
	}
	if !<-attached {
		t.Fatal("AttachSocket rejected the connection")
	}

	// Stop the loop: RunOnLoop keeps accepting tasks (only Terminate rejects
	// them) but nothing ever runs them again. This is the OBS-1 window.
	if err := eventLoop.Stop(); err != nil {
		t.Fatalf("stop event loop: %v", err)
	}

	// The pipe write returns once the reader consumed the chunk, so the
	// reader is guaranteed to reach its delivery wait next.
	if _, err := clientConn.Write([]byte("chunk")); err != nil {
		t.Fatalf("write to socket peer: %v", err)
	}
	// The net.Pipe write above returned only after Read consumed the chunk,
	// so Read is guaranteed to have completed; this sleep just gives the
	// reader time to post the data task and enter its delivery wait.
	time.Sleep(100 * time.Millisecond)

	state, ok := module.sockets.Load(socket)
	if !ok {
		t.Fatal("socket state was not registered")
	}
	st := state.(*socketState)

	// Mirror Runtime.Close(): close host resources (which closes the socket
	// resource) before terminating the event loop, which drops the queued
	// delivery task so its callback never runs.
	bridgeRuntime.CloseResources()
	eventLoop.Terminate()

	// readerDone is closed by the reader goroutine's defer, its last action,
	// so its closure is deterministic proof that the reader exited.
	started := time.Now()
	select {
	case <-st.readerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("reader goroutine is stuck waiting for a data delivery the stopped event loop will never run")
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("reader took %s to exit after close; expected an immediate unblock", elapsed)
	}
}

// newEventsLoop builds an event loop whose require registry can resolve the
// "events" module, which net sockets and servers are built on.
func newEventsLoop() *loop.EventLoop {
	registry := require.NewRegistry()
	registry.RegisterNativeModule("events", events.Load)
	return loop.NewEventLoop(loop.WithRegistry(registry))
}

// assertPeerClosed asserts the connection was closed by the server: a read
// returns promptly instead of blocking until the deadline. A timeout means
// the peer is still open (the FD leaked).
func assertPeerClosed(t *testing.T, connection net.Conn) {
	t.Helper()
	_ = connection.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := connection.Read(make([]byte, 1)); err == nil {
		t.Fatal("connection is still open: read returned data instead of EOF")
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		t.Fatal("connection is still open after runtime close: FD leaked")
	}
}

// TestAcceptHandoffClosedRuntimeDoesNotLeakConnection is the fix-1 regression
// test for the Accept handoff window. The accept goroutine used to queue a
// RunOnLoop task to take ownership of the accepted connection. When the loop
// is stopped, RunOnLoop still queues the task (only Terminate rejects it) but
// nothing runs it, and Terminate then drops it: the connection leaked. The
// fix registers the connection as a runtime resource before queueing, so
// CloseResources closes it even though the queued task never runs.
func TestAcceptHandoffClosedRuntimeDoesNotLeakConnection(t *testing.T) {
	eventLoop := newEventsLoop()
	if err := eventLoop.Start(); err != nil {
		t.Fatalf("start event loop: %v", err)
	}
	defer eventLoop.Terminate()
	bridgeRuntime := bridge.New(eventLoop, 5*time.Second)
	module := New(bridgeRuntime, true)

	// Build the server and start listening on the loop goroutine (both touch
	// VM state). The listen callback fires via RunOnLoop.
	var server *engine.Object
	listening := make(chan struct{}, 1)
	if !eventLoop.RunOnLoop(func(vm *moejs.Runtime) {
		server = module.newNetServer(vm)
	}) {
		t.Fatal("event loop is not running")
	}
	if !eventLoop.RunOnLoop(func(vm *moejs.Runtime) {
		_, err := native.Call(vm, native.Get(vm, server, "listen"), native.From(vm, server), native.From(vm, 0), native.From(vm, func(_ *moejs.Realm, _ moejs.Value, _ []moejs.Value) (moejs.Value, error) {
			listening <- struct{}{}
			return moejs.Undefined(), nil
		}))
		if err != nil {
			panic(err)
		}
	}) {
		t.Fatal("event loop is not running")
	}
	select {
	case <-listening:
	case <-time.After(5 * time.Second):
		t.Fatal("listening event never fired")
	}

	// Resolve the assigned port through the server's address binding.
	port := make(chan int, 1)
	if !eventLoop.RunOnLoop(func(vm *moejs.Runtime) {
		value, err := native.Call(vm, native.Get(vm, server, "address"), native.From(vm, server))
		if err != nil || value.IsNull() || value.IsUndefined() {
			return
		}
		port <- int(native.Int(vm, native.Get(vm, native.Object(vm, value), "port")))
	}) {
		t.Fatal("event loop is not running")
	}
	var listenPort int
	select {
	case listenPort = <-port:
	case <-time.After(2 * time.Second):
		t.Fatal("server address was not available")
	}
	if listenPort == 0 {
		t.Fatal("server address port is zero")
	}

	// Stop the loop: RunOnLoop keeps accepting tasks but nothing runs them
	// again, so the accept handoff task is queued and later dropped by
	// Terminate. This is the window where an unmanaged connection leaks.
	if err := eventLoop.Stop(); err != nil {
		t.Fatalf("stop event loop: %v", err)
	}

	client, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(listenPort)), 2*time.Second)
	if err != nil {
		t.Fatalf("dial server: %v", err)
	}
	defer client.Close()
	// Give the accept goroutine time to accept the connection and queue the
	// (never-run) handoff task.
	time.Sleep(200 * time.Millisecond)

	// Mirror Runtime.Close(): close host resources first, then terminate the
	// loop, which drops the queued handoff task.
	bridgeRuntime.CloseResources()
	eventLoop.Terminate()

	assertPeerClosed(t, client)
}

// TestDialHandoffClosedRuntimeDoesNotLeakConnection is the fix-1 regression
// test for the DialContext handoff window: a successful dial must be managed
// by a runtime resource before its RunOnLoop task is queued, so Runtime.Close
// landing in that window closes the connection instead of leaking it behind a
// queued task that Terminate drops.
func TestDialHandoffClosedRuntimeDoesNotLeakConnection(t *testing.T) {
	eventLoop := newEventsLoop()
	if err := eventLoop.Start(); err != nil {
		t.Fatalf("start event loop: %v", err)
	}
	defer eventLoop.Terminate()
	bridgeRuntime := bridge.New(eventLoop, 5*time.Second)
	module := New(bridgeRuntime, false)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	accepted := make(chan net.Conn, 1)
	go func() {
		connection, acceptErr := listener.Accept()
		if acceptErr == nil {
			accepted <- connection
		}
	}()

	// Occupy the loop so the dial goroutine's RunOnLoop handoff task stays
	// queued and never runs before CloseResources drops it.
	started := make(chan struct{})
	release := make(chan struct{})
	if !eventLoop.RunOnLoop(func(vm *moejs.Runtime) {
		_ = module.netConnect(vm, []moejs.Value{native.From(vm, port), native.From(vm, "127.0.0.1")})
		close(started)
		<-release
	}) {
		t.Fatal("event loop is not running")
	}
	<-started

	var serverConn net.Conn
	select {
	case serverConn = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("dial never reached the listener")
	}
	defer serverConn.Close()
	// Give the dial goroutine time to queue its handoff task behind the
	// blocked loop task.
	time.Sleep(200 * time.Millisecond)

	// Mirror Runtime.Close(): close host resources, stop the loop so the
	// queued handoff task never runs, then terminate to drop it.
	bridgeRuntime.CloseResources()
	eventLoop.StopNoWait()
	close(release)
	eventLoop.Terminate()

	assertPeerClosed(t, serverConn)
}
