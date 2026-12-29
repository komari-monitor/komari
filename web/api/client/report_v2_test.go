package client

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari/cmd/flags"
	"github.com/komari-monitor/komari/database/dbcore"
	v2 "github.com/komari-monitor/komari/protocol/v2"
)

func TestMain(m *testing.M) {
	flags.DatabaseType = flags.DatabaseTypeSQLite
	flags.DatabaseFile = "file:komari_web_api_client_test?mode=memory&cache=shared"
	db := dbcore.GetDBInstance()
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
	}
	os.Exit(m.Run())
}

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

func TestReadMaybeCompressedBodyRejectsOversizedAndGzipBomb(t *testing.T) {
	// 1. Plain body exceeding maxV2RPCPayloadBytes.
	plainBig := bytes.Repeat([]byte("a"), int(maxV2RPCPayloadBytes)+1024)
	plainReq := httptest.NewRequest(http.MethodPost, "/api/clients/v2/rpc", bytes.NewReader(plainBig))
	if _, err := readMaybeCompressedBody(plainReq); !errors.Is(err, errV2PayloadTooLarge) {
		t.Fatalf("oversized plain err = %v, want errV2PayloadTooLarge", err)
	}

	// 2. Small gzip bomb that decompresses beyond maxV2RPCPayloadBytes.
	var gzBuf bytes.Buffer
	zw := gzip.NewWriter(&gzBuf)
	chunk := bytes.Repeat([]byte("0"), 64*1024)
	for written := int64(0); written <= maxV2RPCPayloadBytes+64*1024; written += int64(len(chunk)) {
		if _, err := zw.Write(chunk); err != nil {
			t.Fatalf("gzip write: %v", err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	if int64(gzBuf.Len()) >= maxV2RPCPayloadBytes/10 {
		t.Fatalf("expected small compressed payload, got %d bytes", gzBuf.Len())
	}

	gzReq := httptest.NewRequest(http.MethodPost, "/api/clients/v2/rpc", bytes.NewReader(gzBuf.Bytes()))
	gzReq.Header.Set("Content-Encoding", "gzip")
	if _, err := readMaybeCompressedBody(gzReq); !errors.Is(err, errV2PayloadTooLarge) {
		t.Fatalf("gzip bomb err = %v, want errV2PayloadTooLarge", err)
	}

	// 3. UploadV2RPC returns 413 for authenticated agent sending oversized body.
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/api/clients/v2/rpc", func(c *gin.Context) {
		c.Set("client_uuid", "agent-1")
		UploadV2RPC(c)
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/clients/v2/rpc", bytes.NewReader(gzBuf.Bytes()))
	req.Header.Set("Content-Encoding", "gzip")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("UploadV2RPC gzip bomb status = %d, want 413 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestWebSocketV2RPCEnforcesReadLimit(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/api/clients/v2/rpc", func(c *gin.Context) {
		c.Set("client_uuid", "agent-ws-limit-test")
		WebSocketV2RPC(c)
	})
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/clients/v2/rpc?token=tok"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial /api/clients/v2/rpc failed: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	// Valid small JSON-RPC request works.
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"jsonrpc":"2.0","id":"1","method":"agent.pull"}`)); err != nil {
		t.Fatalf("write small v2 ws frame: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, msg, err := conn.ReadMessage(); err != nil || !strings.Contains(string(msg), `"result"`) {
		t.Fatalf("small v2 ws reply = (%q, %v), want result", string(msg), err)
	}

	// Oversized frame exceeding maxV2RPCPayloadBytes causes server to drop the connection.
	oversized := bytes.Repeat([]byte("x"), int(maxV2RPCPayloadBytes)+4096)
	_ = conn.WriteMessage(websocket.TextMessage, oversized)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("expected connection close after sending oversized frame to /api/clients/v2/rpc")
	}
}
