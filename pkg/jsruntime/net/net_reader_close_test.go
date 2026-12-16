package net

import (
	"net"
	"testing"
	"time"

	moejs "github.com/Calcium-Ion/moejs"
	"github.com/Calcium-Ion/moejs/engine"
	"github.com/komari-monitor/komari/pkg/jsruntime/internal/bridge"
	"github.com/komari-monitor/komari/pkg/jsruntime/loop"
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
