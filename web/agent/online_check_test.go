package agent

// 功能索引：
//   L16 TestIsAgentOnlineMatchesOnlineList  IsAgentOnline 與 GetAllOnlineUUIDs 成員等價
//   L26 TestOfflineCheckAllocs             離線快速失敗不得配置（SwitchAgentVersion / GetStartupConfig）
//   L42 BenchmarkSwitchVersionOffline      200 節點在線時 SwitchAgentVersion 離線檢查成本
//   L51 BenchmarkGetStartupConfigOffline   200 節點在線時 GetStartupConfig 離線檢查成本

import (
	"context"
	"slices"
	"testing"
	"time"
)

func TestIsAgentOnlineMatchesOnlineList(t *testing.T) {
	seedOnline(t, []string{"ws", "both"}, []string{"both", "post"}, []string{"gone"})
	online := GetAllOnlineUUIDs()
	for _, uuid := range []string{"ws", "both", "post", "gone", "unknown"} {
		if got, want := IsAgentOnline(uuid), slices.Contains(online, uuid); got != want {
			t.Fatalf("IsAgentOnline(%q) = %v, want %v", uuid, got, want)
		}
	}
}

func TestOfflineCheckAllocs(t *testing.T) {
	connected, present := onlineFixture(100)
	seedOnline(t, connected, present, nil)
	if got := testing.AllocsPerRun(100, func() { _ = SwitchAgentVersion("missing", "v2") }); got != 0 {
		t.Fatalf("SwitchAgentVersion offline: %v allocs, want 0", got)
	}
	base := testing.AllocsPerRun(100, func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		cancel()
		_ = ctx.Err()
	})
	if got := testing.AllocsPerRun(100, func() { _, _ = GetStartupConfig(context.Background(), "missing") }); got > base {
		t.Fatalf("GetStartupConfig offline: %v allocs, context alone %v", got, base)
	}
}

func BenchmarkSwitchVersionOffline(b *testing.B) {
	connected, present := onlineFixture(100)
	seedOnline(b, connected, present, nil)
	b.ReportAllocs()
	for b.Loop() {
		_ = SwitchAgentVersion("missing", "v2")
	}
}

func BenchmarkGetStartupConfigOffline(b *testing.B) {
	connected, present := onlineFixture(100)
	seedOnline(b, connected, present, nil)
	b.ReportAllocs()
	for b.Loop() {
		_, _ = GetStartupConfig(context.Background(), "missing")
	}
}
