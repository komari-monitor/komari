package public

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/utils"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type discardStaticWriter struct {
	header http.Header
	status int
	bytes  int
}

func (w *discardStaticWriter) Header() http.Header { return w.header }
func (w *discardStaticWriter) Write(p []byte) (int, error) {
	w.bytes += len(p)
	return len(p), nil
}
func (w *discardStaticWriter) WriteHeader(code int) { w.status = code }

func findLargestJSAsset(t testing.TB, distDir string) string {
	t.Helper()
	assetsDir := filepath.Join(distDir, "assets")
	entries, err := os.ReadDir(assetsDir)
	if err != nil {
		t.Fatal(err)
	}
	var bestName string
	var bestSize int64
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".js") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.Size() > bestSize && info.Size() < 1<<20 {
			bestSize = info.Size()
			bestName = e.Name()
		}
	}
	if bestName == "" {
		t.Fatal("no JS asset found")
	}
	return "/assets/" + bestName
}

func BenchmarkServeStaticAsset(b *testing.B) {
	gin.SetMode(gin.ReleaseMode)
	distDir := b.TempDir()
	if err := extractDistArchive(embeddedDistArchive, distDir); err != nil {
		b.Fatal(err)
	}
	oldDir := defaultDistCacheDir
	defaultDistCacheDir = distDir
	b.Cleanup(func() { defaultDistCacheDir = oldDir })

	gdb, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		b.Fatal(err)
	}
	config.SetDb(gdb)
	_ = config.Set(config.ThemeKey, DefaultTheme)

	r := gin.New()
	Static(r.Group("/"), func(handlers ...gin.HandlerFunc) {
		r.NoRoute(handlers...)
	})
	assetPath := findLargestJSAsset(b, distDir)
	req := httptest.NewRequest(http.MethodGet, assetPath, nil)
	rw := &discardStaticWriter{header: make(http.Header)}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for k := range rw.header {
			delete(rw.header, k)
		}
		rw.status = 0
		rw.bytes = 0
		r.ServeHTTP(rw, req)
		if rw.status != http.StatusOK || rw.bytes == 0 {
			b.Fatalf("status=%d bytes=%d", rw.status, rw.bytes)
		}
	}
}

func BenchmarkExtractDistArchive(b *testing.B) {
	dir := b.TempDir()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := extractDistArchive(embeddedDistArchive, dir); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPrepareDefaultDistWarm(b *testing.B) {
	dir := b.TempDir()
	oldDir := defaultDistCacheDir
	defaultDistCacheDir = dir
	b.Cleanup(func() { defaultDistCacheDir = oldDir })

	if err := PrepareDefaultDist(); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := PrepareDefaultDist(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkPrepareDefaultDistWarmRelease(b *testing.B) {
	dir := b.TempDir()
	oldDir := defaultDistCacheDir
	oldHash := utils.VersionHash
	oldVersion := utils.CurrentVersion
	defaultDistCacheDir = dir
	utils.VersionHash = "bench-release"
	utils.CurrentVersion = "1.0.0"
	b.Cleanup(func() {
		defaultDistCacheDir = oldDir
		utils.VersionHash = oldHash
		utils.CurrentVersion = oldVersion
	})

	if err := PrepareDefaultDist(); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := PrepareDefaultDist(); err != nil {
			b.Fatal(err)
		}
	}
}
