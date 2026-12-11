package agent

import (
	"fmt"
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func seedBenchReports(uuids []string, countPerUUID int, base time.Time) {
	for _, id := range uuids {
		DeleteLatestReport(id)
		for j := 0; j < countPerUUID; j++ {
			RecordReport(v2.Report{
				UUID:      id,
				CPU:       v2.CPUReport{Usage: float64(j % 100)},
				UpdatedAt: base.Add(time.Duration(j) * 500 * time.Millisecond),
			})
		}
	}
}

func BenchmarkRecordReportSteadyState(b *testing.B) {
	const numClients = 64
	uuids := make([]string, numClients)
	for i := range uuids {
		uuids[i] = fmt.Sprintf("bench-node-%03d", i)
	}
	b.Cleanup(func() {
		for _, id := range uuids {
			DeleteLatestReport(id)
		}
	})

	base := time.Now().UTC().Add(-45 * time.Second)
	seedBenchReports(uuids, 60, base)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if i > 0 && i%(numClients*64) == 0 {
			b.StopTimer()
			seedBenchReports(uuids, 60, time.Now().UTC().Add(-45*time.Second))
			b.StartTimer()
		}
		RecordReport(v2.Report{
			UUID:        uuids[i%numClients],
			CPU:         v2.CPUReport{Usage: 42.5},
			Ram:         v2.RamReport{Total: 8 << 30, Used: 3 << 30},
			Network:     v2.NetworkReport{Up: 1000, Down: 2000, TotalUp: 100000, TotalDown: 200000},
			Connections: v2.ConnectionsReport{TCP: 30, UDP: 5},
			UpdatedAt:   time.Now().UTC(),
		})
	}
}

func BenchmarkGetAllOnlineUUIDs100(b *testing.B) {
	uuids := make([]string, 100)
	for i := range uuids {
		uuids[i] = fmt.Sprintf("bench-online-%03d", i)
		SetConnectedClients(uuids[i], nil)
	}
	b.Cleanup(func() {
		for _, id := range uuids {
			DeleteConnectedClients(id)
		}
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res := GetAllOnlineUUIDs()
		if len(res) < 100 {
			b.Fatalf("expected >= 100 online UUIDs, got %d", len(res))
		}
	}
}

func BenchmarkCopyLatestReports100(b *testing.B) {
	uuids := make([]string, 100)
	now := time.Now().UTC()
	for i := range uuids {
		uuids[i] = fmt.Sprintf("bench-latest-%03d", i)
		RecordReport(v2.Report{
			UUID:      uuids[i],
			CPU:       v2.CPUReport{Usage: 12.5},
			UpdatedAt: now,
		})
	}
	b.Cleanup(func() {
		for _, id := range uuids {
			DeleteLatestReport(id)
		}
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m := GetLatestReport()
		if len(m) < 100 {
			b.Fatalf("expected >= 100 latest reports, got %d", len(m))
		}
	}
}

func BenchmarkCopyLatestReportsInto100(b *testing.B) {
	uuids := make([]string, 100)
	now := time.Now().UTC()
	for i := range uuids {
		uuids[i] = fmt.Sprintf("bench-latest-into-%03d", i)
		RecordReport(v2.Report{
			UUID:      uuids[i],
			CPU:       v2.CPUReport{Usage: 12.5},
			UpdatedAt: now,
		})
	}
	b.Cleanup(func() {
		for _, id := range uuids {
			DeleteLatestReport(id)
		}
	})

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		dst := make(map[string]v2.Report, 100)
		CopyLatestReportsInto(dst, nil)
		if len(dst) < 100 {
			b.Fatalf("expected >= 100 latest reports, got %d", len(dst))
		}
	}
}
