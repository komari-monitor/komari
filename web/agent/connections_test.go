package agent

import (
	"slices"
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
	"github.com/komari-monitor/komari/web/connection"
)

func TestRecentReportRingWrapAroundAndOrdering(t *testing.T) {
	const uuid = "test-ring-node"
	DeleteLatestReport(uuid)
	t.Cleanup(func() { DeleteLatestReport(uuid) })

	base := time.Now().UTC().Add(-40 * time.Second)
	// Push 150 in-order samples (wraps initial cap 16 -> 32 -> 64 -> 128 -> 256 and exercises wrap-around).
	for i := 0; i < 150; i++ {
		RecordReport(v2.Report{
			UUID:      uuid,
			CPU:       v2.CPUReport{Usage: float64(i)},
			UpdatedAt: base.Add(time.Duration(i) * 200 * time.Millisecond),
		})
	}
	got := GetRecentReports(uuid)
	if len(got) != 150 {
		t.Fatalf("len(GetRecentReports) = %d, want 150", len(got))
	}
	for i, r := range got {
		if r.CPU.Usage != float64(i) {
			t.Fatalf("idx %d usage = %v, want %d", i, r.CPU.Usage, i)
		}
	}

	// Out-of-order insertion inside the ring.
	midTS := base.Add(10*200*time.Millisecond + 100*time.Millisecond)
	RecordReport(v2.Report{
		UUID:      uuid,
		CPU:       v2.CPUReport{Usage: 999.5},
		UpdatedAt: midTS,
	})
	got = GetRecentReports(uuid)
	if len(got) != 151 {
		t.Fatalf("len after out-of-order insert = %d, want 151", len(got))
	}
	for i := 1; i < len(got); i++ {
		if got[i].UpdatedAt.Before(got[i-1].UpdatedAt) {
			t.Fatalf("reports out of order at %d: %v < %v", i, got[i].UpdatedAt, got[i-1].UpdatedAt)
		}
	}
	if got[11].CPU.Usage != 999.5 {
		t.Fatalf("out-of-order report landed at wrong index: idx 11 = %v, want 999.5", got[11].CPU.Usage)
	}
}

func TestRecentReportRingPruneAndZeroing(t *testing.T) {
	ring := &recentReportRing{}
	base := time.Now().UTC().Add(-2 * time.Minute)
	for i := 0; i < 20; i++ {
		ring.push(v2.Report{
			UUID:      "n1",
			GPU:       &v2.GPUDetailReport{Count: 1},
			UpdatedAt: base.Add(time.Duration(i) * 5 * time.Second),
		})
	}
	// Advance head past wrap boundary by pruning first 12, pushing 8, pruning 5.
	ring.prune(base.Add(12 * 5 * time.Second))
	if ring.count != 8 {
		t.Fatalf("after first prune count = %d, want 8", ring.count)
	}
	for i := 0; i < 8; i++ {
		ring.push(v2.Report{
			UUID:      "n1",
			GPU:       &v2.GPUDetailReport{Count: 2},
			UpdatedAt: base.Add(time.Duration(20+i) * 5 * time.Second),
		})
	}
	ring.prune(base.Add(22 * 5 * time.Second))
	snap := ring.snapshot()
	if len(snap) != 6 {
		t.Fatalf("len(snap) = %d, want 6", len(snap))
	}
	// Verify evicted slots were zeroed to release nested pointers.
	for i := 0; i < len(ring.items); i++ {
		isActive := false
		for j := 0; j < ring.count; j++ {
			if (ring.head+j)%len(ring.items) == i {
				isActive = true
				break
			}
		}
		if !isActive && ring.items[i].GPU != nil {
			t.Fatalf("evicted ring slot %d still retains GPU pointer", i)
		}
	}
}

func TestGetAllOnlineUUIDsAndCopyLatestReportsInto(t *testing.T) {
	u1, u2, u3 := "online-u1", "online-u2", "presence-u3"
	SetConnectedClients(u1, &connection.SafeConn{})
	SetConnectedClients(u2, &connection.SafeConn{})
	RecordReport(v2.Report{UUID: u1, CPU: v2.CPUReport{Usage: 11}, UpdatedAt: time.Now().UTC()})
	RecordReport(v2.Report{UUID: u2, CPU: v2.CPUReport{Usage: 22}, UpdatedAt: time.Now().UTC()})
	t.Cleanup(func() {
		DeleteConnectedClients(u1)
		DeleteConnectedClients(u2)
		SetPresence(u3, 1, false)
		DeleteLatestReport(u1)
		DeleteLatestReport(u2)
	})

	// Fast path (empty presenceOnly).
	online := GetAllOnlineUUIDs()
	if !slices.Contains(online, u1) || !slices.Contains(online, u2) {
		t.Fatalf("fast-path online missing clients: %v", online)
	}

	// Slow path (non-empty presenceOnly with duplicate and expired entry).
	KeepAlivePresence(u1, 1, time.Minute)
	KeepAlivePresence(u3, 2, time.Minute)
	online = GetAllOnlineUUIDs()
	countU1 := 0
	for _, id := range online {
		if id == u1 {
			countU1++
		}
	}
	if countU1 != 1 || !slices.Contains(online, u3) {
		t.Fatalf("presence dedup failed: online=%v", online)
	}

	// CopyLatestReportsInto filtered and unfiltered.
	dst := make(map[string]v2.Report)
	CopyLatestReportsInto(dst, func(uuid string) bool { return uuid == u1 })
	if len(dst) != 1 || dst[u1].CPU.Usage != 11 {
		t.Fatalf("filtered CopyLatestReportsInto = %+v", dst)
	}

	dstAll := make(map[string]v2.Report)
	CopyLatestReportsInto(dstAll, nil)
	if dstAll[u1].CPU.Usage != 11 || dstAll[u2].CPU.Usage != 22 {
		t.Fatalf("unfiltered CopyLatestReportsInto = %+v", dstAll)
	}
}
