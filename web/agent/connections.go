package agent

import (
	"maps"
	"sort"
	"sync"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
	"github.com/komari-monitor/komari/web/connection"
)

var (
	connectedClients = make(map[string]*connection.SafeConn)
	v2Clients        = make(map[string]struct{})
	latestReport     = make(map[string]*v2.Report)
	recentReports    = make(map[string]*recentReportRing)
	// presenceOnly stores online state for non-WebSocket agents.
	// value keeps connectionID and a soft expiration to avoid flicker
	presenceOnly = make(map[string]struct {
		id     int64
		expire time.Time
	})
	mu = sync.RWMutex{}
)

const recentReportRetention = time.Minute

type recentReportRing struct {
	items []v2.Report
	head  int
	count int
}

func (r *recentReportRing) at(i int) v2.Report {
	return r.items[(r.head+i)%len(r.items)]
}

func (r *recentReportRing) set(i int, report v2.Report) {
	r.items[(r.head+i)%len(r.items)] = report
}

func (r *recentReportRing) prune(cutoff time.Time) {
	for r.count > 0 && r.items[r.head].UpdatedAt.Before(cutoff) {
		r.items[r.head] = v2.Report{}
		r.head++
		if r.head == len(r.items) {
			r.head = 0
		}
		r.count--
	}
}

func (r *recentReportRing) grow() {
	newCap := len(r.items) * 2
	if newCap == 0 {
		newCap = 16
	}
	next := make([]v2.Report, newCap)
	if r.count > 0 {
		if r.head+r.count <= len(r.items) {
			copy(next, r.items[r.head:r.head+r.count])
		} else {
			n := copy(next, r.items[r.head:])
			copy(next[n:], r.items[:r.count-n])
		}
	}
	r.items = next
	r.head = 0
}

func (r *recentReportRing) push(report v2.Report) {
	if r.count == len(r.items) {
		r.grow()
	}
	if r.count == 0 || !report.UpdatedAt.Before(r.at(r.count-1).UpdatedAt) {
		r.set(r.count, report)
		r.count++
		return
	}
	insertAt := sort.Search(r.count, func(i int) bool {
		return r.at(i).UpdatedAt.After(report.UpdatedAt)
	})
	for i := r.count; i > insertAt; i-- {
		r.set(i, r.at(i-1))
	}
	r.set(insertAt, report)
	r.count++
}

func (r *recentReportRing) snapshot() []v2.Report {
	out := make([]v2.Report, r.count)
	if r.count == 0 {
		return out
	}
	if r.head+r.count <= len(r.items) {
		copy(out, r.items[r.head:r.head+r.count])
	} else {
		n := copy(out, r.items[r.head:])
		copy(out[n:], r.items[:r.count-n])
	}
	return out
}

func GetConnectedClients() map[string]*connection.SafeConn {
	mu.RLock()
	defer mu.RUnlock()
	return maps.Clone(connectedClients)
}

func SetConnectedClients(uuid string, conn *connection.SafeConn) {
	mu.Lock()
	defer mu.Unlock()
	connectedClients[uuid] = conn
}

func MarkV2Client(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	v2Clients[uuid] = struct{}{}
}

func IsV2Client(uuid string) bool {
	mu.RLock()
	defer mu.RUnlock()
	_, ok := v2Clients[uuid]
	return ok
}

func DeleteClientConditionally(uuid string, connToRemove *connection.SafeConn) {
	mu.Lock()
	defer mu.Unlock()

	// 检查当前 map 里的 conn 是否就是要删除的这一个
	if currentConn, exists := connectedClients[uuid]; exists && currentConn == connToRemove {
		delete(connectedClients, uuid)
		delete(v2Clients, uuid)
	}
}
func DeleteConnectedClients(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	// 只从 map 中删除，不再负责关闭连接
	delete(connectedClients, uuid)
	delete(v2Clients, uuid)
}

// SetPresence sets or clears presence for non-WebSocket agents.
// When present=false, it only clears if the connectionID matches current one.
// KeepAlivePresence sets presence with TTL for non-WebSocket agents.
func KeepAlivePresence(uuid string, connectionID int64, ttl time.Duration) {
	mu.Lock()
	defer mu.Unlock()
	presenceOnly[uuid] = struct {
		id     int64
		expire time.Time
	}{id: connectionID, expire: time.Now().Add(ttl)}
}

var defaultPresenceTTL = 20 * time.Second

// SetPresence keeps compatibility with existing callers.
func SetPresence(uuid string, connectionID int64, present bool) {
	mu.Lock()
	defer mu.Unlock()
	if present {
		presenceOnly[uuid] = struct {
			id     int64
			expire time.Time
		}{id: connectionID, expire: time.Now().Add(defaultPresenceTTL)}
		return
	}
	if cur, ok := presenceOnly[uuid]; ok && cur.id == connectionID {
		delete(presenceOnly, uuid)
	}
}

// GetAllOnlineUUIDs returns a de-duplicated list of online UUIDs from both WebSocket and non-WebSocket agents.
func GetAllOnlineUUIDs() []string {
	mu.RLock()
	defer mu.RUnlock()
	if len(presenceOnly) == 0 {
		res := make([]string, 0, len(connectedClients))
		for k := range connectedClients {
			res = append(res, k)
		}
		return res
	}
	set := make(map[string]struct{}, len(connectedClients)+len(presenceOnly))
	for k := range connectedClients {
		set[k] = struct{}{}
	}
	now := time.Now()
	for k, v := range presenceOnly {
		if v.expire.After(now) {
			set[k] = struct{}{}
		}
	}
	res := make([]string, 0, len(set))
	for k := range set {
		res = append(res, k)
	}
	return res
}
func GetLatestReport() map[string]*v2.Report {
	mu.RLock()
	defer mu.RUnlock()
	reportCopy := make(map[string]*v2.Report, len(latestReport))
	for k, v := range latestReport {
		item := *v
		reportCopy[k] = &item
	}
	return reportCopy
}

// CopyLatestReportsInto copies latest reports matching include directly into dst
// without allocating intermediate pointer wrappers per client.
func CopyLatestReportsInto(dst map[string]v2.Report, include func(uuid string) bool) {
	mu.RLock()
	defer mu.RUnlock()
	for k, v := range latestReport {
		if include != nil && !include(k) {
			continue
		}
		dst[k] = *v
	}
}

// RecordReport updates the latest runtime state and keeps only the short raw
// window used by recent-status compatibility endpoints.
func RecordReport(report v2.Report) {
	if report.UUID == "" {
		return
	}
	if report.UpdatedAt.IsZero() {
		report.UpdatedAt = time.Now().UTC()
	} else {
		report.UpdatedAt = report.UpdatedAt.UTC()
	}
	mu.Lock()
	defer mu.Unlock()
	if latest := latestReport[report.UUID]; latest == nil || !report.UpdatedAt.Before(latest.UpdatedAt) {
		item := report
		latestReport[report.UUID] = &item
	}
	cutoff := time.Now().UTC().Add(-recentReportRetention)
	ring := recentReports[report.UUID]
	if ring != nil {
		ring.prune(cutoff)
	}
	if report.UpdatedAt.Before(cutoff) {
		if ring != nil && ring.count == 0 {
			delete(recentReports, report.UUID)
		}
		return
	}
	if ring == nil {
		ring = &recentReportRing{}
		recentReports[report.UUID] = ring
	}
	ring.push(report)
}

func GetRecentReports(uuid string) []v2.Report {
	mu.Lock()
	defer mu.Unlock()
	ring := recentReports[uuid]
	if ring == nil {
		return []v2.Report{}
	}
	ring.prune(time.Now().UTC().Add(-recentReportRetention))
	if ring.count == 0 {
		delete(recentReports, uuid)
		return []v2.Report{}
	}
	return ring.snapshot()
}

func DeleteLatestReport(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	delete(latestReport, uuid)
	delete(recentReports, uuid)
}
