package agent

// L8  BenchmarkGetLatestReport
// L16 BenchmarkGetLatestReportFor

import "testing"

func BenchmarkGetLatestReport(b *testing.B) {
	seedLatestReports(b, 200)
	b.ReportAllocs()
	for b.Loop() {
		_ = GetLatestReport()
	}
}

func BenchmarkGetLatestReportFor(b *testing.B) {
	seedLatestReports(b, 200)
	b.ReportAllocs()
	for b.Loop() {
		_ = GetLatestReportFor("rep-7")
	}
}
