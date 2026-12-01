package client

// rpcEnvelope keeps params as raw JSON so each method decodes its own params
// once instead of building an interface{} tree and re-encoding it.
//
// Functions:
//   L21  reportRPCBody             realistic agent.report request body
//   L53  TestBindV2ParamsAbsent    absent/null params decode to zero values
//   L68  TestParseReportRPC        envelope + typed params decode
//   L100 TestParseReportRPCAllocs  allocation budget for the parse path
//   L118 BenchmarkParseReportRPC

import (
	"encoding/json"
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func reportRPCBody(tb testing.TB) []byte {
	tb.Helper()
	report := v2.Report{
		UUID:        "node-1",
		CPU:         v2.CPUReport{Name: "AMD EPYC 7B13", Cores: 4, Arch: "x86_64", Usage: 12.5},
		Ram:         v2.RamReport{Total: 8e9, Used: 2e9},
		Swap:        v2.RamReport{Total: 2e9, Used: 1e8},
		Load:        v2.LoadReport{Load1: 0.1, Load5: 0.2, Load15: 0.3},
		Disk:        v2.DiskReport{Total: 1e11, Used: 4e10},
		Network:     v2.NetworkReport{Up: 1024, Down: 2048, TotalUp: 1 << 40, TotalDown: 2 << 40},
		Connections: v2.ConnectionsReport{TCP: 10, UDP: 2},
		GPU:         &v2.GPUDetailReport{Count: 1, AverageUsage: 7.25},
		Uptime:      86400,
		Process:     120,
		UpdatedAt:   time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
	}
	params, err := json.Marshal(v2.ReportParams{Report: report, AckEventIDs: []string{"evt-1", "evt-2"}})
	if err != nil {
		tb.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  v2.MethodAgentReport,
		"params":  json.RawMessage(params),
	})
	if err != nil {
		tb.Fatal(err)
	}
	return body
}

func TestBindV2ParamsAbsent(t *testing.T) {
	var ping v2.PingResultParams
	for _, raw := range []json.RawMessage{nil, json.RawMessage("null")} {
		if err := bindV2Params(raw, &ping); err != nil {
			t.Fatalf("bind %q: %v", raw, err)
		}
		if ping != (v2.PingResultParams{}) {
			t.Fatalf("bind %q left %+v, want zero", raw, ping)
		}
	}
	if err := bindV2Params(json.RawMessage(`{"task_id":5}`), &ping); err != nil || ping.TaskID != 5 {
		t.Fatalf("bind task_id: %+v, %v", ping, err)
	}
}

func TestParseReportRPC(t *testing.T) {
	var env rpcEnvelope
	if err := json.Unmarshal(reportRPCBody(t), &env); err != nil {
		t.Fatal(err)
	}
	var params v2.ReportParams
	if err := bindV2Params(env.Params, &params); err != nil {
		t.Fatal(err)
	}
	if env.JSONRPC != v2.Version || env.Method != v2.MethodAgentReport || env.ID != float64(1) {
		t.Fatalf("envelope = %+v", env)
	}
	r := params.Report
	if r.UUID != "node-1" || r.CPU.Usage != 12.5 || r.Ram.Total != 8e9 || r.Network.TotalUp != 1<<40 ||
		!r.UpdatedAt.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) || len(params.AckEventIDs) != 2 {
		t.Fatalf("params = %+v", params)
	}
	for _, body := range []string{
		`{"jsonrpc":"2.0","id":1,"method":"agent.report","params":null}`,
		`{"jsonrpc":"2.0","id":1,"method":"agent.report"}`,
	} {
		var env rpcEnvelope
		if err := json.Unmarshal([]byte(body), &env); err != nil {
			t.Fatal(err)
		}
		var empty v2.ReportParams
		if err := bindV2Params(env.Params, &empty); err != nil || empty.Report.UUID != "" {
			t.Fatalf("body %s: %+v, %v", body, empty, err)
		}
	}
}

func TestParseReportRPCAllocs(t *testing.T) {
	body := reportRPCBody(t)
	parse := func() {
		var env rpcEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			panic(err)
		}
		var params v2.ReportParams
		if err := bindV2Params(env.Params, &params); err != nil {
			panic(err)
		}
		_ = params.Report.UUID
	}
	if allocs := testing.AllocsPerRun(200, parse); allocs > 28 {
		t.Fatalf("report rpc parse allocates %.0f times, want <= 28", allocs)
	}
}

func BenchmarkParseReportRPC(b *testing.B) {
	body := reportRPCBody(b)
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	for b.Loop() {
		var env rpcEnvelope
		if err := json.Unmarshal(body, &env); err != nil {
			b.Fatal(err)
		}
		var params v2.ReportParams
		if err := bindV2Params(env.Params, &params); err != nil {
			b.Fatal(err)
		}
		if params.Report.UUID != "node-1" {
			b.Fatal("uuid")
		}
	}
}
