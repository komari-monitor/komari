package jsonrpc

import (
	"context"
	"encoding/json"
	"math"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/komari-monitor/komari/database/dbcore"
	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/internal/metricstore"
	"github.com/komari-monitor/komari/pkg/rpc"
)

func TestPingRPCSummariesUseAllVisibleProbes(t *testing.T) {
	ctx := rpc.NewContextWithMeta(context.Background(), &rpc.ContextMeta{})
	prev, err := config.GetAs[string](metricstore.MetricDBDSNKey, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.Set(metricstore.MetricDBDSNKey, filepath.Join(t.TempDir(), "metrics.db")); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := metricstore.CloseStoreContext(ctx); err != nil {
			t.Error(err)
		}
		if err := config.Set(metricstore.MetricDBDSNKey, prev); err != nil {
			t.Error(err)
		}
	})
	if err := metricstore.InitializeStore(); err != nil {
		t.Fatal(err)
	}
	db := dbcore.GetDBInstance()
	task := models.PingTask{Name: "ping-rollup-test", Type: "tcp", Interval: 12, Clients: models.StringArray{"ping-a", "ping-c", "ping-hidden", "ping-step"}}
	if err := db.Create(&task).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Delete(&task) })
	start := time.Now().UTC().Truncate(time.Minute).Add(-10 * time.Minute)
	for client, values := range map[string][]int{
		"ping-a":      {20, 20, 20, 20, -1},
		"ping-c":      {20, -1, -1, -1, 20},
		"ping-hidden": {1, 1000, 1000, -1, -1},
		"ping-step":   {10, 10, 10, 10, 10, 90, 90, 90, 90, 90},
	} {
		node := models.Client{UUID: client, Token: client, Hidden: client == "ping-hidden"}
		if err := db.Create(&node).Error; err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Where("uuid = ?", client).Delete(&models.Client{}) })
		for i, v := range values {
			if err := metricstore.WritePingRecord(ctx, models.PingRecord{Client: client, TaskId: task.Id, Time: start.Add(time.Duration(i) * 12 * time.Second), Value: v}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := metricstore.GetStore().FlushAllHot(ctx); err != nil {
		t.Fatal(err)
	}
	result, rpcErr := publicGetPingMetricStats(ctx, &rpc.JsonRpcRequest{Params: map[string]any{"task_id": task.Id, "hours": 1}})
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	stats := result.(publicPingMetricStatsResponse).Stats
	if len(stats) != 3 {
		t.Fatalf("unexpected visible stats %+v", stats)
	}
	for _, s := range stats {
		if s.Min == nil || s.P50 == nil || s.P99 == nil || s.StdDev == nil {
			t.Fatalf("missing statistics %+v", s)
		}
		if s.EntityID == "ping-step" {
			if *s.P50 != 50 || *s.P99 != 90 || *s.StdDev != 40 || s.P99P50Ratio <= 0 {
				t.Fatalf("cross-bucket stats %+v", s)
			}
			continue
		}
		want := map[string]float64{"ping-a": 20, "ping-c": 60}
		if *s.Min != 20 || *s.P50 != 20 || *s.P99 != 20 || *s.StdDev != 0 || s.Loss != want[s.EntityID] || s.Total != 5 {
			t.Fatalf("unexpected stats %+v", s)
		}
	}

	for _, tc := range []struct {
		name    string
		handler rpc.Handler
		params  map[string]any
	}{
		{"public", publicGetPingRecords, map[string]any{"task_id": strconv.Itoa(int(task.Id)), "hours": "1", "max_count": 1}},
		{"common", getRecords, map[string]any{"type": "ping", "task_id": task.Id, "hours": 1, "maxCount": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, e := tc.handler(ctx, &rpc.JsonRpcRequest{Params: tc.params})
			if e != nil {
				t.Fatal(e)
			}
			data, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				Count int
				Basic []struct {
					Client   string
					Loss     float64
					Min, Max int
				} `json:"basic_info"`
				Tasks []struct {
					Total, Min, Max, Avg int
					Loss                 float64
				}
				Records []struct{ Client string }
			}
			if err := json.Unmarshal(data, &out); err != nil {
				t.Fatal(err)
			}
			if out.Count != 1 || len(out.Records) != 1 || out.Records[0].Client == "ping-hidden" || len(out.Basic) != 3 || len(out.Tasks) != 1 {
				t.Fatalf("sampling or visibility: %s", data)
			}
			want := map[string]float64{"ping-a": 20, "ping-c": 60, "ping-step": 0}
			for _, b := range out.Basic {
				if loss, ok := want[b.Client]; !ok || b.Loss != loss || (b.Client != "ping-step" && (b.Min != 20 || b.Max != 20)) {
					t.Fatalf("client summary: %s", data)
				}
			}
			s := out.Tasks[0]
			if s.Total != 20 || s.Min != 10 || s.Max != 90 || s.Avg != 38 || math.Abs(s.Loss-20) > 1e-9 {
				t.Fatalf("task summary: %s", data)
			}
		})
	}
}
