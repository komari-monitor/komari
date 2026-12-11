package client

import (
	"encoding/json"
	"testing"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func BenchmarkDecodeV2Report(b *testing.B) {
	payload := []byte(`{"jsonrpc":"2.0","id":"1","method":"agent.report","params":{"report":{"cpu":{"usage":23.45},"ram":{"total":17179869184,"used":8589934592},"swap":{"total":2147483648,"used":1048576},"load":{"load1":1.23,"load5":0.95,"load15":0.78},"disk":{"total":107374182400,"used":42949672960},"network":{"up":102400,"down":204800,"totalUp":9876543210,"totalDown":12345678901},"connections":{"tcp":128,"udp":14},"uptime":345600,"process":187,"message":""},"ack_event_ids":["evt-1","evt-2"]}}`)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var req inboundV2Request
		if err := json.Unmarshal(payload, &req); err != nil {
			b.Fatal(err)
		}
		var params v2.ReportParams
		if err := bindV2Params(req.Params, &params); err != nil {
			b.Fatal(err)
		}
		if params.Report.Process != 187 {
			b.Fatalf("unexpected process=%d", params.Report.Process)
		}
	}
}
