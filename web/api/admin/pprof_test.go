package admin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestBuildTruncatedPprofSummaryHeap(t *testing.T) {
	var raw strings.Builder
	raw.WriteString("heap profile: 40: 409600 [100: 1024000] @ heap/1048576\n")
	for i := 1; i <= 40; i++ {
		if i > 1 {
			raw.WriteString("\n")
		}
		fmt.Fprintf(&raw, "1: 1024 [1: 1024] @ 0x%x\n#\t0x%x\tgithub.com/komari-monitor/komari/sample.Func%d+0x10\t/app/file.go:%d\n", i, i, i, i)
	}
	// Simulate mid-line truncation inside an incomplete trailing entry
	captured := raw.String() + "\n1: 512 [1: 512] @ 0xdead\n#\t0xincomplete_line"

	summary := string(buildTruncatedPprofSummary("heap", []byte(captured), maxPprofPreviewBytes))

	for _, want := range []string{
		"# Komari pprof Summary (profile=heap",
		"HeapAlloc=",
		"HeapInuse=",
		"NumGC=",
		"heap profile: 40: 409600",
		fmt.Sprintf("shown_entries=%d", maxPprofSummaryEntries),
		"... (truncated; download full .pprof file for remaining entries)",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary missing %q:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "incomplete_line") {
		t.Fatalf("summary retained incomplete trailing line:\n%s", summary)
	}
	if strings.Contains(summary, "Func35") {
		t.Fatalf("summary exceeded maxPprofSummaryEntries cap (%d):\n%s", maxPprofSummaryEntries, summary)
	}
}

func TestBuildTruncatedPprofSummaryGoroutine(t *testing.T) {
	var raw strings.Builder
	raw.WriteString("goroutine profile: total 50\n10 @ 0x100 0x200\n#\t0x100\tmain.worker+0x12\t/app/worker.go:10\n\n")
	raw.WriteString("5 @ 0x300 0x400\n#\t0x300\tmain.poller+0x20\t/app/poller.go:25\n\n")
	raw.WriteString("1 @ 0x999\n#\t0x999\tpartial_trailing_stack")

	summary := string(buildTruncatedPprofSummary("goroutine", []byte(raw.String()), maxPprofPreviewBytes))

	for _, want := range []string{
		"# Komari pprof Summary (profile=goroutine",
		"# Runtime: Goroutines=",
		"main.worker",
		"main.poller",
	} {
		if !strings.Contains(summary, want) {
			t.Fatalf("goroutine summary missing %q:\n%s", want, summary)
		}
	}
	if strings.Contains(summary, "partial_trailing_stack") {
		t.Fatalf("goroutine summary retained partial trailing block:\n%s", summary)
	}
}

func TestPreviewPprofTargetTruncatedReturnsSummary(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/pprof/heap", func(c *gin.Context) {
		previewPprofTargetWithLimit(c, pprofTarget{Name: "heap"}, 256)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/pprof/heap?format=text", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Pprof-Truncated"); got != "true" {
		t.Fatalf("X-Pprof-Truncated = %q, want true", got)
	}
	if got := w.Header().Get("X-Pprof-Preview-Mode"); got != "summary" {
		t.Fatalf("X-Pprof-Preview-Mode = %q, want summary", got)
	}
	if !strings.Contains(w.Body.String(), "# Komari pprof Summary (profile=heap") {
		t.Fatalf("response missing summary banner:\n%s", w.Body.String())
	}
}

func TestPreviewPprofTargetWithinLimitReturnsFullText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/pprof/threadcreate", func(c *gin.Context) {
		previewPprofTargetWithLimit(c, pprofTarget{Name: "threadcreate"}, maxPprofPreviewBytes)
	})

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/pprof/threadcreate?format=text", nil)
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Pprof-Truncated"); got != "" {
		t.Fatalf("X-Pprof-Truncated = %q, want empty", got)
	}
	if !strings.Contains(w.Body.String(), "threadcreate profile:") {
		t.Fatalf("unexpected threadcreate output:\n%s", w.Body.String())
	}
}
