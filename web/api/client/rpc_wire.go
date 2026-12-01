package client

// Wire shapes for the v2 JSON-RPC transport.
//   rpcEnvelope    request decoded with params kept as raw bytes
//   bindV2Params   raw params decode into a typed target
//   rpcAck / rpcEvents / rpcReportAck
//                  typed result shapes for success replies; field order
//                  keeps the encoded bytes identical to the map replies
//                  they replace.

import (
	"encoding/json"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

// rpcEnvelope keeps params undecoded so each method binds straight into its
// own typed struct instead of building a generic map first.
type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
	ID      any             `json:"id"`
}

// bindV2Params decodes the raw params member; an absent or null member leaves
// the target zeroed.
func bindV2Params(raw json.RawMessage, target any) error {
	if len(raw) == 0 {
		return nil
	}
	return json.Unmarshal(raw, target)
}

type rpcAck struct {
	Status string `json:"status"`
}

type rpcEvents struct {
	Events []v2.Event `json:"events"`
}

type rpcReportAck struct {
	Events []v2.Event `json:"events"`
	Status string     `json:"status"`
}
