package client

// Test and benchmark locations in this file:
//   L42  TestRPCPullResultTyped          pull reply is typed and byte-identical
//   L47  TestRPCStartupConfigResultTyped  startup-config ack is typed and byte-identical
//   L86  TestRPCPullAllocs                pull reply plus encoding allocation budget
//   L99  BenchmarkHandleV2RPCPull         per-request cost of the pull hot path

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
	agent_runtime "github.com/komari-monitor/komari/web/agent"
)

func pullRequest() rpcEnvelope {
	return rpcEnvelope{JSONRPC: v2.Version, ID: 1, Method: v2.MethodAgentPull, Params: json.RawMessage("{}")}
}

func assertTypedWire(t *testing.T, resp v2.Response, want string) {
	t.Helper()
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	if kind := reflect.TypeOf(resp.Result).Kind(); kind == reflect.Map {
		t.Fatalf("result is a %s, want a typed struct", kind)
	}
	wire, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	if string(wire) != want {
		t.Fatalf("reply changed on the wire: got %s want %s", wire, want)
	}
}

func TestRPCPullResultTyped(t *testing.T) {
	resp := handleV2RPC("rpc-pull-typed", pullRequest(), false, false)
	assertTypedWire(t, resp, `{"jsonrpc":"2.0","id":1,"result":{"events":[]}}`)
}

func TestRPCStartupConfigResultTyped(t *testing.T) {
	uuid := fmt.Sprintf("rpc-startup-typed-%d", time.Now().UnixNano())
	agent_runtime.SetPresence(uuid, 1, true)
	agent_runtime.MarkV2Client(uuid)
	t.Cleanup(func() { agent_runtime.SetPresence(uuid, 1, false) })

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = agent_runtime.GetStartupConfig(context.Background(), uuid)
	}()
	requestID := ""
	for range 200 {
		for _, event := range agent_runtime.TakeV2Events(uuid, nil, 0) {
			if event.Method == v2.MethodAgentStartupConfig {
				requestID = event.Params.(v2.StartupConfigParams).RequestID
			}
		}
		if requestID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if requestID == "" {
		t.Fatal("startup config request was not dispatched")
	}
	raw, err := json.Marshal(v2.StartupConfigResult{RequestID: requestID})
	if err != nil {
		t.Fatal(err)
	}
	req := rpcEnvelope{JSONRPC: v2.Version, ID: 7, Method: v2.MethodAgentStartupConfigResult, Params: raw}
	resp := handleV2RPC(uuid, req, false, false)
	if resp.Error != nil {
		t.Fatalf("unexpected error: %+v", resp.Error)
	}
	<-done
	assertTypedWire(t, resp, `{"jsonrpc":"2.0","id":7,"result":{"status":"success"}}`)
}

func TestRPCPullAllocs(t *testing.T) {
	req := pullRequest()
	agent_runtime.MarkV2Client("rpc-pull-allocs")
	allocs := testing.AllocsPerRun(200, func() {
		if _, err := json.Marshal(handleV2RPC("rpc-pull-allocs", req, false, false)); err != nil {
			panic(err)
		}
	})
	if allocs > 8 {
		t.Fatalf("pull reply allocates %.0f times, want <= 8", allocs)
	}
}

func BenchmarkHandleV2RPCPull(b *testing.B) {
	req := pullRequest()
	agent_runtime.MarkV2Client("rpc-pull-bench")
	b.ReportAllocs()
	for b.Loop() {
		if _, err := json.Marshal(handleV2RPC("rpc-pull-bench", req, false, false)); err != nil {
			b.Fatal(err)
		}
	}
}
