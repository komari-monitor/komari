package tasks

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/komari-monitor/komari/database/models"
	"github.com/komari-monitor/komari/internal/metricstore"
	"github.com/komari-monitor/komari/internal/sampling"
)

// PingClientSummary is the per-client aggregate shared by ping RPC adapters.
type PingClientSummary struct {
	Total       int
	Loss        int
	Min         int
	Max         int
	LossPercent float64
}

// PingTaskSummary is the per-task aggregate shared by ping RPC adapters.
type PingTaskSummary struct {
	Total       int
	Loss        int
	Valid       int
	Min         int
	Max         int
	Avg         int
	Latest      int
	P50         int
	P99         int
	LossPercent float64
	P99P50Ratio float64
}

// PingVolatility normalizes the P99–P50 spread by a baseline clamped to
// 10–50 ms, so a valid zero median still captures latency spikes.
func PingVolatility(p50, p99 float64) float64 {
	if p50 >= 0 && p99 >= p50 {
		return (p99 - p50) / max(min(p50, 50.0), 10.0)
	}
	return 0
}

// PingSummary aggregates records once so legacy and public ping handlers only
// differ in response shape.
type PingSummary struct {
	Clients map[string]PingClientSummary
	Tasks   map[uint]PingTaskSummary
}

type pingAccumulator struct {
	total, loss, valid, min, max int
}

func (a *pingAccumulator) add(b metricstore.PingBucket) {
	n := b.ValidCount()
	a.total += b.Latency.Count
	a.loss += b.Latency.Count - n
	if n == 0 {
		return
	}
	if a.valid == 0 || b.Min < a.min {
		a.min = b.Min
	}
	a.max = max(a.max, b.Max)
	a.valid += n
}

type pingTaskAccumulator struct {
	pingAccumulator
	sum          int64
	latest       int
	latestTime   time.Time
	distribution *metricstore.TDigest
}

// QueryPingRecords applies visibility once, before computing any statistics
// or allocating the response's sampling budget.
func QueryPingRecords(ctx context.Context, uuid string, taskID int, start, end time.Time, hidden map[string]bool) ([]models.PingRecord, PingSummary, error) {
	buckets, err := metricstore.GetPingBuckets(ctx, uuid, taskID, start, end)
	if err != nil {
		return nil, PingSummary{}, err
	}
	records, summary := visiblePingSummary(buckets, hidden)
	return records, summary, nil
}

func visiblePingSummary(buckets []metricstore.PingBucket, hidden map[string]bool) ([]models.PingRecord, PingSummary) {
	visible := buckets[:0]
	for _, b := range buckets {
		if !hidden[b.Client] {
			visible = append(visible, b)
		}
	}
	records := make([]models.PingRecord, len(visible))
	for i, b := range visible {
		records[i] = b.Record()
	}
	return records, summarizePingBuckets(visible)
}

// SummarizePingRecords treats each raw record as one probe.
func SummarizePingRecords(recs []models.PingRecord) PingSummary {
	buckets := make([]metricstore.PingBucket, len(recs))
	for i, r := range recs {
		buckets[i] = metricstore.PingBucket{
			Client: r.Client, TaskID: r.TaskId, Time: r.Time, Last: r.Value,
			Min: r.Value, Max: r.Value, Mean: float64(r.Value),
			Latency: metricstore.AggregatePoint{Count: 1, Value: float64(r.Value)},
		}
	}
	return summarizePingBuckets(buckets)
}

func summarizePingBuckets(buckets []metricstore.PingBucket) PingSummary {
	clients := make(map[string]*pingAccumulator)
	taskMap := make(map[uint]*pingTaskAccumulator)
	for _, b := range buckets {
		cs := clients[b.Client]
		if cs == nil {
			cs = &pingAccumulator{}
			clients[b.Client] = cs
		}
		ts := taskMap[b.TaskID]
		if ts == nil {
			ts = &pingTaskAccumulator{latest: -1, distribution: metricstore.NewTDigest(0)}
			taskMap[b.TaskID] = ts
		}
		cs.add(b)
		ts.add(b)
		ts.sum += int64(math.Round(b.Mean * float64(b.ValidCount())))
		b.Latency.AddPingDistribution(ts.distribution)
		if b.Last >= 0 && (ts.latestTime.IsZero() || b.Time.After(ts.latestTime)) {
			ts.latestTime = b.Time
			ts.latest = b.Last
		}
	}

	out := PingSummary{Clients: make(map[string]PingClientSummary, len(clients)), Tasks: make(map[uint]PingTaskSummary, len(taskMap))}
	for client, v := range clients {
		loss := 0.0
		if v.total > 0 {
			loss = float64(v.loss) / float64(v.total) * 100
		}
		out.Clients[client] = PingClientSummary{Total: v.total, Loss: v.loss, Min: v.min, Max: v.max, LossPercent: loss}
	}
	for id, v := range taskMap {
		loss := 0.0
		if v.total > 0 {
			loss = float64(v.loss) / float64(v.total) * 100
		}
		avg, p50, p99 := 0, 0, 0
		ratio := 0.0
		if v.valid > 0 {
			avg = int(v.sum / int64(v.valid))
			p50 = int(math.Round(v.distribution.PingQuantile(.5)))
			p99 = int(math.Round(v.distribution.PingQuantile(.99)))
			ratio = PingVolatility(float64(p50), float64(p99))
		}
		out.Tasks[id] = PingTaskSummary{
			Total: v.total, Loss: v.loss, Valid: v.valid, Min: v.min, Max: v.max,
			Avg: avg, Latest: v.latest, P50: p50, P99: p99, LossPercent: loss, P99P50Ratio: ratio,
		}
	}
	return out
}

// SamplePingRecordsByTask applies the legacy ping maxCount policy: allocate
// points proportionally by task, sample each task evenly and return ascending
// by time. Statistics must be computed from the unsampled records.
func SamplePingRecordsByTask(recs []models.PingRecord, maxCount int) []models.PingRecord {
	if maxCount <= 0 || len(recs) <= maxCount {
		return recs
	}
	groups := make(map[uint][]models.PingRecord)
	for _, r := range recs {
		groups[r.TaskId] = append(groups[r.TaskId], r)
	}
	meta := make([]sampling.Group[uint], 0, len(groups))
	for id, points := range groups {
		sort.Slice(points, func(i, j int) bool { return points[i].Time.Before(points[j].Time) })
		groups[id] = points
		meta = append(meta, sampling.Group[uint]{Key: id, Length: len(points)})
	}
	targets := sampling.AllocateTargets(meta, maxCount)
	out := make([]models.PingRecord, 0, maxCount)
	for id, points := range groups {
		out = append(out, sampling.SampleEvenly(points, targets[id])...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out
}
