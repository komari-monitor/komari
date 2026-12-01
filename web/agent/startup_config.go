package agent

// 功能索引：
//   L30 GetStartupConfig       向在線 agent 取啟動設定（離線快速失敗走 IsAgentOnline）
//   L72 ResolveStartupConfig   將回應綁定至已驗證的 agent

import (
	"context"
	"errors"
	"sync"
	"time"

	v2 "github.com/komari-monitor/komari/protocol/v2"
)

var (
	ErrStartupConfigOffline = errors.New("agent is not connected")
	ErrStartupConfigTimeout = errors.New("agent startup configuration timed out; the agent may need an update")
	startupConfigMu         sync.Mutex
	startupConfigPending    = make(map[string]startupConfigCall)
)

type startupConfigCall struct {
	uuid     string
	response chan v2.StartupConfigResult
}

// GetStartupConfig holds credentials only for the lifetime of this request.
// The caller must require administrator access.
func GetStartupConfig(ctx context.Context, uuid string) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !IsAgentOnline(uuid) {
		return nil, ErrStartupConfigOffline
	}
	requestID := newV2EventID()
	response := make(chan v2.StartupConfigResult, 1)
	startupConfigMu.Lock()
	startupConfigPending[requestID] = startupConfigCall{uuid: uuid, response: response}
	startupConfigMu.Unlock()
	defer func() {
		startupConfigMu.Lock()
		delete(startupConfigPending, requestID)
		startupConfigMu.Unlock()
	}()
	if !DispatchV2Event(uuid, v2.MethodAgentStartupConfig, v2.StartupConfigParams{RequestID: requestID}) {
		return nil, ErrStartupConfigOffline
	}
	select {
	case result := <-response:
		if result.Error != "" {
			// Do not reflect an arbitrary agent message that might contain secrets.
			return nil, errors.New("agent could not provide startup configuration")
		}
		if result.Config == nil {
			return nil, errors.New("agent returned an empty startup configuration")
		}
		return result.Config, nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, ErrStartupConfigTimeout
		}
		return nil, ctx.Err()
	}
}

// ResolveStartupConfig binds the response to the authenticated agent, never to
// an agent ID supplied in the response body.
func ResolveStartupConfig(uuid string, result v2.StartupConfigResult) bool {
	startupConfigMu.Lock()
	defer startupConfigMu.Unlock()
	wait, ok := startupConfigPending[result.RequestID]
	if !ok || wait.uuid != uuid {
		return false
	}
	delete(startupConfigPending, result.RequestID)
	wait.response <- result
	return true
}
