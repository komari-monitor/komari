package agent

// Server-side queue of v2 events for agents that are temporarily unreachable.
//   - DispatchV2Event / DispatchPing: live websocket delivery with queue fallback.
//   - IsAgentOnline / EnqueueV2Event / newV2EventID: queueing.
//   - coalesceV2EventLocked / v2EventCoalesce / v2EventBind: drop superseded events.
//   - ackV2EventsLocked / pruneExpiredV2EventsLocked: queue maintenance.
//   - TakeV2Events / AckV2Events / WaitV2Events: delivery and acknowledgement.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

const (
	v2EventQueueLimit = 128
	v2EventTTL        = 5 * time.Minute
	v2PingEventTTL    = 3 * time.Second
	// File operations may include a remote read/search with a 90 second
	// deadline, so queued file commands need a little headroom while an agent
	// reconnects.
	v2FileEventTTL = 2 * time.Minute
)

type v2EventQueue struct {
	events []v2.Event
	signal chan struct{}
	// waiters counts goroutines parked on signal; it is only replaced while
	// someone is listening.
	waiters int
}

var (
	v2EventMu     sync.Mutex
	v2EventQueues = make(map[string]*v2EventQueue)
)

func getV2EventQueueLocked(uuid string) *v2EventQueue {
	q := v2EventQueues[uuid]
	if q == nil {
		q = &v2EventQueue{signal: make(chan struct{})}
		v2EventQueues[uuid] = q
	}
	return q
}

func DispatchV2Event(uuid, method string, params any) bool {
	if conn := GetConnectedClient(uuid); conn != nil {
		payload := v2.Request{JSONRPC: v2.Version, Method: method, Params: params}
		if conn.WriteJSON(payload) == nil {
			return true
		}
	}
	if !IsV2Client(uuid) {
		return false
	}
	EnqueueV2Event(uuid, method, params)
	return true
}

func DispatchPing(uuid string, params v2.PingParams) bool {
	if conn := GetConnectedClient(uuid); conn != nil {
		payload := v2.Request{JSONRPC: v2.Version, Method: v2.MethodAgentPing, Params: params}
		if conn.WriteJSON(payload) == nil {
			return true
		}
	}
	if !IsV2Client(uuid) {
		return false
	}
	EnqueueV2Event(uuid, v2.MethodAgentPing, params)
	return true
}

func IsAgentOnline(uuid string) bool {
	mu.RLock()
	defer mu.RUnlock()
	return connectedClients[uuid] != nil || presenceOnly[uuid].expire.After(time.Now())
}

func EnqueueV2Event(uuid, method string, params any) v2.Event {
	now := time.Now().UTC()
	ttl := v2EventTTL
	if method == v2.MethodAgentPing {
		ttl = v2PingEventTTL
	} else if method == v2.MethodAgentFile {
		ttl = v2FileEventTTL
	} else if method == v2.MethodAgentStartupConfig {
		ttl = 20 * time.Second
	}
	event := v2.Event{
		ID:        newV2EventID(),
		Method:    method,
		Params:    params,
		CreatedAt: now,
		ExpiresAt: now.Add(ttl),
	}

	v2EventMu.Lock()
	q := getV2EventQueueLocked(uuid)
	pruneExpiredV2EventsLocked(q)
	coalesceV2EventLocked(q, event)
	q.events = append(q.events, event)
	if len(q.events) > v2EventQueueLimit {
		q.events = q.events[len(q.events)-v2EventQueueLimit:]
	}
	if q.waiters > 0 {
		close(q.signal)
		q.signal = make(chan struct{})
	}
	v2EventMu.Unlock()

	return event
}

func newV2EventID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("%d", time.Now().UnixNano())
}

// v2Coalesce identifies queued events that replace each other.
type v2Coalesce struct {
	method  string
	request string
	task    uint64
}

func coalesceV2EventLocked(q *v2EventQueue, event v2.Event) {
	key, ok := v2EventCoalesce(event)
	if !ok {
		return
	}
	filtered := q.events[:0]
	for _, existing := range q.events {
		if other, match := v2EventCoalesce(existing); !match || other != key {
			filtered = append(filtered, existing)
		}
	}
	q.events = filtered
}

func v2EventCoalesce(event v2.Event) (v2Coalesce, bool) {
	switch event.Method {
	case v2.MethodAgentTerminal:
		if params, ok := v2EventBind[v2.TerminalRequestParams](event.Params); ok && params.RequestID != "" {
			return v2Coalesce{method: event.Method, request: params.RequestID}, true
		}
	case v2.MethodAgentPing:
		if params, ok := v2EventBind[v2.PingParams](event.Params); ok && params.TaskID != 0 {
			return v2Coalesce{method: event.Method, task: uint64(params.TaskID)}, true
		}
	}
	return v2Coalesce{}, false
}

// v2EventBind reads typed params directly; any other shape round-trips through JSON.
// The fallback variable is declared after the type switch so typed params never
// allocate.
func v2EventBind[T any](raw any) (T, bool) {
	switch p := raw.(type) {
	case T:
		return p, true
	case *T:
		if p != nil {
			return *p, true
		}
		var zero T
		return zero, false
	}
	var params T
	return params, bindV2EventParams(raw, &params) == nil
}

func bindV2EventParams(raw any, target any) error {
	b, err := json.Marshal(raw)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, target)
}

func ackV2EventsLocked(q *v2EventQueue, ackIDs []string) {
	if len(ackIDs) == 0 || len(q.events) == 0 {
		return
	}
	acked := make(map[string]struct{}, len(ackIDs))
	for _, id := range ackIDs {
		acked[id] = struct{}{}
	}
	filtered := q.events[:0]
	for _, event := range q.events {
		if _, ok := acked[event.ID]; !ok {
			filtered = append(filtered, event)
		}
	}
	q.events = filtered
}

func pruneExpiredV2EventsLocked(q *v2EventQueue) {
	if len(q.events) == 0 {
		return
	}
	now := time.Now().UTC()
	filtered := q.events[:0]
	for _, event := range q.events {
		if event.ExpiresAt.IsZero() {
			filtered = append(filtered, event)
			continue
		}
		if event.ExpiresAt.After(now) {
			filtered = append(filtered, event)
		}
	}
	q.events = filtered
}

func TakeV2Events(uuid string, ackIDs []string, limit int) []v2.Event {
	v2EventMu.Lock()
	defer v2EventMu.Unlock()

	q := getV2EventQueueLocked(uuid)
	ackV2EventsLocked(q, ackIDs)
	pruneExpiredV2EventsLocked(q)
	return takeV2EventsLocked(q, limit)
}

func AckV2Events(uuid string, ackIDs []string) {
	if len(ackIDs) == 0 {
		return
	}
	v2EventMu.Lock()
	defer v2EventMu.Unlock()

	q := v2EventQueues[uuid]
	if q == nil {
		return
	}
	ackV2EventsLocked(q, ackIDs)
}

func takeV2EventsLocked(q *v2EventQueue, limit int) []v2.Event {
	if limit <= 0 || limit > len(q.events) {
		limit = len(q.events)
	}
	events := make([]v2.Event, limit)
	copy(events, q.events[:limit])
	return events
}

func WaitV2Events(uuid string, ackIDs []string, timeout time.Duration) []v2.Event {
	v2EventMu.Lock()
	q := getV2EventQueueLocked(uuid)
	ackV2EventsLocked(q, ackIDs)
	pruneExpiredV2EventsLocked(q)
	events := takeV2EventsLocked(q, v2EventQueueLimit)
	if len(events) > 0 || timeout <= 0 {
		v2EventMu.Unlock()
		return events
	}
	signal := q.signal
	q.waiters++
	v2EventMu.Unlock()
	defer func() {
		v2EventMu.Lock()
		q.waiters--
		v2EventMu.Unlock()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-signal:
	case <-timer.C:
	}
	return TakeV2Events(uuid, nil, v2EventQueueLimit)
}
