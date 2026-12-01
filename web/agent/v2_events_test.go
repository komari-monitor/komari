package agent

// Coalescing of queued v2 events.
//   - TestV2EventCoalesceTyped: typed, pointer and map params resolve to the same identity.
//   - TestV2EventCoalesceAllocs: scanning typed events allocates nothing.
//   - TestNewV2EventID: ids are 16 hex chars, unique and cost one allocation.
//   - TestEnqueueKeepsSignalWithoutWaiter / TestWaitV2EventsWakesOnEnqueue: the wake-up
//     channel is only replaced when someone is parked on it, and parked waiters still wake.
//   - BenchmarkEnqueuePing: end-to-end cost of queueing a ping behind a full queue.

import (
	"encoding/hex"
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func deleteV2EventQueue(uuid string) {
	v2EventMu.Lock()
	delete(v2EventQueues, uuid)
	v2EventMu.Unlock()
}

func queuedIDs(q *v2EventQueue) string {
	ids := ""
	for _, e := range q.events {
		ids += e.ID + ","
	}
	return ids
}

func TestV2EventCoalesceTyped(t *testing.T) {
	q := &v2EventQueue{events: []v2.Event{
		{ID: "typed", Method: v2.MethodAgentPing, Params: v2.PingParams{TaskID: 1}},
		{ID: "ptr", Method: v2.MethodAgentPing, Params: &v2.PingParams{TaskID: 2}},
		{ID: "map", Method: v2.MethodAgentPing, Params: map[string]any{"ping_task_id": 3}},
		{ID: "term", Method: v2.MethodAgentTerminal, Params: v2.TerminalRequestParams{RequestID: "r1"}},
		{ID: "exec", Method: v2.MethodAgentExec, Params: v2.ExecParams{TaskID: "1"}},
	}}
	steps := []struct {
		event v2.Event
		want  string
	}{
		{v2.Event{Method: v2.MethodAgentPing, Params: map[string]any{"ping_task_id": 1}}, "ptr,map,term,exec,"},
		{v2.Event{Method: v2.MethodAgentPing, Params: v2.PingParams{TaskID: 2}}, "map,term,exec,"},
		{v2.Event{Method: v2.MethodAgentPing, Params: v2.PingParams{TaskID: 3}}, "term,exec,"},
		{v2.Event{Method: v2.MethodAgentPing, Params: v2.PingParams{}}, "term,exec,"},
		{v2.Event{Method: v2.MethodAgentTerminal, Params: map[string]any{"request_id": "r1"}}, "exec,"},
		{v2.Event{Method: v2.MethodAgentTerminal, Params: v2.TerminalRequestParams{}}, "exec,"},
		{v2.Event{Method: v2.MethodAgentExec, Params: v2.ExecParams{TaskID: "1"}}, "exec,"},
	}
	for _, s := range steps {
		coalesceV2EventLocked(q, s.event)
		if got := queuedIDs(q); got != s.want {
			t.Fatalf("%s params=%T: got %q want %q", s.event.Method, s.event.Params, got, s.want)
		}
	}
}

func TestV2EventCoalesceAllocs(t *testing.T) {
	q := &v2EventQueue{events: make([]v2.Event, 16)}
	for i := range q.events {
		q.events[i] = v2.Event{Method: v2.MethodAgentPing, Params: v2.PingParams{TaskID: uint(i + 1)}}
	}
	fresh := v2.Event{Method: v2.MethodAgentPing, Params: v2.PingParams{TaskID: 99}}
	if got := testing.AllocsPerRun(100, func() { coalesceV2EventLocked(q, fresh) }); got != 0 {
		t.Fatalf("allocations: %v", got)
	}
}

func TestNewV2EventID(t *testing.T) {
	seen := make(map[string]struct{}, 1000)
	for i := 0; i < 1000; i++ {
		id := newV2EventID()
		if len(id) != 16 {
			t.Fatalf("id %q: length %d", id, len(id))
		}
		if _, err := hex.DecodeString(id); err != nil {
			t.Fatalf("id %q: not hex: %v", id, err)
		}
		if _, dup := seen[id]; dup {
			t.Fatalf("duplicate id %q", id)
		}
		seen[id] = struct{}{}
	}
	if got := testing.AllocsPerRun(100, func() { _ = newV2EventID() }); got != 1 {
		t.Fatalf("allocations: %v", got)
	}
}

func TestEnqueueKeepsSignalWithoutWaiter(t *testing.T) {
	const uuid = "test-signal-idle"
	defer deleteV2EventQueue(uuid)
	EnqueueV2Event(uuid, v2.MethodAgentExec, nil)
	v2EventMu.Lock()
	before := v2EventQueues[uuid].signal
	v2EventMu.Unlock()
	EnqueueV2Event(uuid, v2.MethodAgentExec, nil)
	v2EventMu.Lock()
	after := v2EventQueues[uuid].signal
	v2EventMu.Unlock()
	if before != after {
		t.Fatal("signal replaced without a waiter")
	}
}

func TestWaitV2EventsWakesOnEnqueue(t *testing.T) {
	const uuid = "test-signal-wait"
	defer deleteV2EventQueue(uuid)
	done := make(chan []v2.Event, 1)
	go func() { done <- WaitV2Events(uuid, nil, 5*time.Second) }()
	time.Sleep(10 * time.Millisecond)
	EnqueueV2Event(uuid, v2.MethodAgentExec, nil)
	select {
	case events := <-done:
		if len(events) != 1 || events[0].Method != v2.MethodAgentExec {
			t.Fatalf("events: %+v", events)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter not woken")
	}
}

func BenchmarkEnqueuePing(b *testing.B) {
	const uuid = "bench-coalesce"
	defer deleteV2EventQueue(uuid)
	for i := 0; i < 16; i++ {
		EnqueueV2Event(uuid, v2.MethodAgentPing, v2.PingParams{TaskID: uint(i + 1)})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		EnqueueV2Event(uuid, v2.MethodAgentPing, v2.PingParams{TaskID: 99})
	}
}
