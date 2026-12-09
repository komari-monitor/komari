package client

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func TestBindV2ParamsDirectRawMessage(t *testing.T) {
	rawReport := json.RawMessage(`{"report":{"cpu":{"usage":33.5},"ram":{"total":1024,"used":512},"process":42},"ack_event_ids":["e1"]}`)
	var rp v2.ReportParams
	if err := bindV2Params(rawReport, &rp); err != nil {
		t.Fatalf("bindV2Params(report) error = %v", err)
	}
	if rp.Report.CPU.Usage != 33.5 || rp.Report.Ram.Used != 512 || rp.Report.Process != 42 || len(rp.AckEventIDs) != 1 || rp.AckEventIDs[0] != "e1" {
		t.Fatalf("unexpected report params: %+v", rp)
	}

	rawPing := json.RawMessage(`{"task_id":7,"ping_type":"tcp","value":18,"finished_at":"2026-12-09T00:00:00Z"}`)
	var pp v2.PingResultParams
	if err := bindV2Params(rawPing, &pp); err != nil {
		t.Fatalf("bindV2Params(ping) error = %v", err)
	}
	if pp.TaskID != 7 || pp.PingType != "tcp" || pp.Value != 18 {
		t.Fatalf("unexpected ping params: %+v", pp)
	}

	// Empty and null params should succeed without modifying defaults.
	for _, raw := range []json.RawMessage{nil, json.RawMessage(`   `), json.RawMessage(`null`)} {
		pull := v2.PullParams{LastEventID: "keep"}
		if err := bindV2Params(raw, &pull); err != nil {
			t.Fatalf("bindV2Params(%q) error = %v", string(raw), err)
		}
		if pull.LastEventID != "keep" {
			t.Fatalf("expected pull default preserved, got %+v", pull)
		}
	}

	// Invalid JSON params must fail.
	var bad v2.ReportParams
	if err := bindV2Params(json.RawMessage(`{invalid`), &bad); err == nil {
		t.Fatal("expected error for malformed JSON params")
	}

	// handleV2RPC with pull and empty params.
	resp := handleV2RPC("node-1", inboundV2Request{
		JSONRPC: v2.Version,
		Method:  v2.MethodAgentPull,
		ID:      "pull-1",
	}, false, false)
	if resp.Error != nil {
		t.Fatalf("handleV2RPC(pull) error = %+v", resp.Error)
	}

	// handleV2RPC with invalid params returns -32602.
	badResp := handleV2RPC("node-1", inboundV2Request{
		JSONRPC: v2.Version,
		Method:  v2.MethodAgentReport,
		Params:  json.RawMessage(`"not-an-object"`),
		ID:      "rep-1",
	}, false, false)
	if badResp.Error == nil || badResp.Error.Code != -32602 {
		t.Fatalf("expected -32602 error, got %+v", badResp.Error)
	}
}

func TestReadMaybeCompressedBodyPooled(t *testing.T) {
	for i := 0; i < 10; i++ {
		want := []byte(`{"jsonrpc":"2.0","method":"agent.pull","i":` + string(rune('0'+i)) + `}`)
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		if _, err := zw.Write(want); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/clients/v2/rpc", &buf)
		req.Header.Set("Content-Encoding", "gzip")
		got, err := readMaybeCompressedBody(req)
		if err != nil {
			t.Fatalf("iter %d readMaybeCompressedBody(gzip) error = %v", i, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("iter %d got %q, want %q", i, got, want)
		}
	}

	// Corrupted gzip body must return an error and not poison subsequent requests.
	badReq := httptest.NewRequest(http.MethodPost, "/api/clients/v2/rpc", bytes.NewReader([]byte("not-gzip")))
	badReq.Header.Set("Content-Encoding", "gzip")
	if _, err := readMaybeCompressedBody(badReq); err == nil {
		t.Fatal("expected error for invalid gzip payload")
	}

	plainWant := []byte(`{"ok":true}`)
	plainReq := httptest.NewRequest(http.MethodPost, "/api/clients/v2/rpc", bytes.NewReader(plainWant))
	got, err := readMaybeCompressedBody(plainReq)
	if err != nil || !bytes.Equal(got, plainWant) {
		t.Fatalf("plain read = (%q, %v), want %q", got, err, plainWant)
	}
}
