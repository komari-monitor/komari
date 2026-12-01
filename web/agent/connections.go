package agent

// L43  GetConnectedClients / SetConnectedClients / GetConnectedClient
// L61  MarkV2Client / IsV2Client / DeleteClientConditionally / DeleteConnectedClients
// L89  KeepAlivePresence / SetPresence
// L117 GetAllOnlineUUIDs
// L134 GetLatestReport / L147 GetLatestReportFor
// L160 RecordReport
// L187 GetRecentReports / L202 DeleteLatestReport
// The per-agent ring buffer behind recentReports lives in recent_window.go.

import (
	"maps"
	"sync"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
	"github.com/komari-monitor/komari/web/connection"
)

var (
	connectedClients = make(map[string]*connection.SafeConn)
	v2Clients        = make(map[string]struct{})
	latestReport     = make(map[string]v2.Report)
	recentReports    = make(map[string]*recentWindow)
	// presenceOnly stores online state for non-WebSocket agents.
	// value keeps connectionID and a soft expiration to avoid flicker
	presenceOnly = make(map[string]struct {
		id     int64
		expire time.Time
	})
	mu = sync.RWMutex{}
)

const recentReportRetention = time.Minute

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

func GetConnectedClient(uuid string) *connection.SafeConn {
	mu.RLock()
	defer mu.RUnlock()
	return connectedClients[uuid]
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
	now := time.Now()
	res := make([]string, 0, len(connectedClients)+len(presenceOnly))
	for k := range connectedClients {
		res = append(res, k)
	}
	for k, v := range presenceOnly {
		if v.expire.After(now) {
			if _, dup := connectedClients[k]; !dup {
				res = append(res, k)
			}
		}
	}
	return res
}
func GetLatestReport() map[string]*v2.Report {
	mu.RLock()
	defer mu.RUnlock()
	reportCopy := make(map[string]*v2.Report, len(latestReport))
	for k, v := range latestReport {
		item := v
		reportCopy[k] = &item
	}
	return reportCopy
}

// GetLatestReportFor returns a detached copy of one agent's latest report,
// or nil when the agent has not reported yet.
func GetLatestReportFor(uuid string) *v2.Report {
	mu.RLock()
	defer mu.RUnlock()
	v, ok := latestReport[uuid]
	if !ok {
		return nil
	}
	item := v
	return &item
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
	if latest, ok := latestReport[report.UUID]; !ok || !report.UpdatedAt.Before(latest.UpdatedAt) {
		latestReport[report.UUID] = report
	}
	cutoff := time.Now().UTC().Add(-recentReportRetention)
	if report.UpdatedAt.Before(cutoff) {
		return
	}
	window := recentReports[report.UUID]
	if window == nil {
		window = &recentWindow{}
		recentReports[report.UUID] = window
	}
	window.trimBefore(cutoff)
	window.insert(report)
}

func GetRecentReports(uuid string) []v2.Report {
	mu.Lock()
	defer mu.Unlock()
	window := recentReports[uuid]
	if window == nil {
		return []v2.Report{}
	}
	window.trimBefore(time.Now().UTC().Add(-recentReportRetention))
	if window.len == 0 {
		delete(recentReports, uuid)
		return []v2.Report{}
	}
	return window.snapshot()
}

func DeleteLatestReport(uuid string) {
	mu.Lock()
	defer mu.Unlock()
	delete(latestReport, uuid)
	delete(recentReports, uuid)
}
