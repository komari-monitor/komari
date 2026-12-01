package metricstore

// appendReportMetricPoints coverage:
//   TestAppendReportMetricPoints        L30  point order, values and tags
//   TestAppendReportMetricPointsAllocs  L89  spare capacity means no allocation
//   BenchmarkAppendReportPoints         L102 steady-state mapping cost

import (
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/komari-monitor/komari/pkg/metric"
	v2 "github.com/komari-monitor/komari/protocol/v2"
)

var pointsFixtureAt = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func pointsFixture(gpu *v2.GPUDetailReport) v2.Report {
	return v2.Report{
		UUID: "node-1", UpdatedAt: pointsFixtureAt,
		CPU: v2.CPUReport{Usage: 12.5}, Ram: v2.RamReport{Used: 2000}, Swap: v2.RamReport{Used: 100},
		Load: v2.LoadReport{Load1: 0.25}, Disk: v2.DiskReport{Used: 40000},
		Network: v2.NetworkReport{Up: 10, Down: 20}, Connections: v2.ConnectionsReport{TCP: 7, UDP: 2},
		Process: 120, GPU: gpu,
	}
}

func TestAppendReportMetricPoints(t *testing.T) {
	base := []struct {
		name  string
		value float64
	}{
		{MetricCPU, 12.5}, {MetricRAM, 2000}, {MetricSwap, 100}, {MetricLoad, 0.25}, {MetricDisk, 40000},
		{MetricNetIn, 20}, {MetricNetOut, 10}, {MetricNetTotalUp, 0}, {MetricNetTotalDown, 0},
		{MetricTrafficUp, 300}, {MetricTrafficDown, 400}, {MetricProcess, 120}, {MetricConnections, 7}, {MetricConnectionsUDP, 2},
	}
	devices := []v2.GPUDeviceInfo{
		{Name: "iGPU", MemoryTotal: 2048, MemoryUsed: 512, Utilization: 3.5, Temperature: 41},
		{Name: "dGPU", MemoryTotal: 8192, MemoryUsed: 4096, Utilization: 11, Temperature: 66},
	}
	cases := []struct {
		name string
		gpu  *v2.GPUDetailReport
		want int
	}{
		{"no gpu", nil, 14},
		{"gpu without devices", &v2.GPUDetailReport{AverageUsage: 7.25}, 15},
		{"two devices", &v2.GPUDetailReport{AverageUsage: 7.25, DetailedInfo: devices}, 23},
	}
	for _, tc := range cases {
		prefix := []metric.Point{{MetricName: "sentinel", EntityID: "keep"}}
		points := appendReportMetricPoints(prefix, pointsFixture(tc.gpu), 300, 400)
		if len(points) != len(prefix)+tc.want {
			t.Fatalf("%s: got %d points, want %d", tc.name, len(points), tc.want)
		}
		if points[0].MetricName != "sentinel" {
			t.Fatalf("%s: existing points were overwritten", tc.name)
		}
		points = points[len(prefix):]
		for i, want := range base {
			if p := points[i]; p.MetricName != want.name || p.EntityID != "node-1" || !p.Timestamp.Equal(pointsFixtureAt) || p.Value != want.value || p.Tags != nil {
				t.Fatalf("%s: point %d = %+v, want %s=%v without tags", tc.name, i, p, want.name, want.value)
			}
		}
		if tc.gpu == nil {
			continue
		}
		if p := points[14]; p.MetricName != MetricGPU || p.EntityID != "node-1" || p.Value != tc.gpu.AverageUsage || p.Tags != nil {
			t.Fatalf("%s: gpu point = %+v", tc.name, p)
		}
		for i, gpu := range tc.gpu.DetailedInfo {
			wantTags := map[string]string{"device_index": strconv.Itoa(i), "device_name": gpu.Name}
			wantValues := []struct {
				name  string
				value float64
			}{{MetricGPUMem, float64(gpu.MemoryUsed)}, {MetricGPUMemTotal, float64(gpu.MemoryTotal)}, {MetricGPUDeviceUsage, gpu.Utilization}, {MetricGPUTemp, gpu.Temperature}}
			device := points[15+i*4:]
			for j, want := range wantValues {
				if p := device[j]; p.MetricName != want.name || p.EntityID != "node-1" || p.Value != want.value || !reflect.DeepEqual(p.Tags, wantTags) {
					t.Fatalf("%s: device %d point %d = %+v, want %s=%v %v", tc.name, i, j, p, want.name, want.value, wantTags)
				}
			}
		}
	}
}

func TestAppendReportMetricPointsAllocs(t *testing.T) {
	points := make([]metric.Point, 0, 64)
	report := pointsFixture(nil)
	allocs := testing.AllocsPerRun(200, func() {
		points = appendReportMetricPoints(points[:0], report, 1, 2)
	})
	if allocs != 0 {
		t.Fatalf("mapping a report with spare capacity allocates %.0f times, want 0", allocs)
	}
}

var benchPointsSink []metric.Point

func BenchmarkAppendReportPoints(b *testing.B) {
	devices := []v2.GPUDeviceInfo{
		{Name: "iGPU", MemoryTotal: 2048, MemoryUsed: 512, Utilization: 3.5, Temperature: 41},
		{Name: "dGPU", MemoryTotal: 8192, MemoryUsed: 4096, Utilization: 11, Temperature: 66},
	}
	cases := []struct {
		name string
		gpu  *v2.GPUDetailReport
	}{{"no-gpu", nil}, {"two-devices", &v2.GPUDetailReport{AverageUsage: 7.25, DetailedInfo: devices}}}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			report := pointsFixture(tc.gpu)
			points := make([]metric.Point, 0, 512)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				points = appendReportMetricPoints(points[:0], report, 1, 2)
			}
			benchPointsSink = points
		})
	}
}
