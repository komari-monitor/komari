package public

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/internal/config"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestNormalizeHTMLLanguage(t *testing.T) {
	tests := map[string]struct {
		input string
		want  string
	}{
		"hyphen language": {
			input: "zh-CN",
			want:  "zh-CN",
		},
		"underscore language": {
			input: "zh_CN",
			want:  "zh-CN",
		},
		"reject script injection": {
			input: `zh-CN" autofocus`,
		},
		"reject too short": {
			input: "z",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := normalizeHTMLLanguage(tt.input); got != tt.want {
				t.Fatalf("normalizeHTMLLanguage(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestReplaceHTMLLanguage(t *testing.T) {
	tests := map[string]struct {
		html     string
		language string
		want     string
	}{
		"replace existing lang": {
			html:     `<html lang="en"><head></head></html>`,
			language: "zh-CN",
			want:     `<html lang="zh-CN"><head></head></html>`,
		},
		"insert missing lang": {
			html:     `<html><head></head></html>`,
			language: "ja_JP",
			want:     `<html lang="ja-JP"><head></head></html>`,
		},
		"ignore invalid lang": {
			html:     `<html lang="en"><head></head></html>`,
			language: `zh-CN" autofocus`,
			want:     `<html lang="en"><head></head></html>`,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			if got := replaceHTMLLanguage(tt.html, tt.language); got != tt.want {
				t.Fatalf("replaceHTMLLanguage() = %q, want %q", got, tt.want)
			}
		})
	}
}

// sharedDistDir extracts the embedded dist archive once per test binary.
// Extraction dominates these tests' runtime, so both dist-related tests reuse
// a single copy instead of unpacking the archive twice.
var (
	sharedDistOnce sync.Once
	sharedDistPath string
	sharedDistErr  error
)

func extractSharedDist(t *testing.T) string {
	t.Helper()
	sharedDistOnce.Do(func() {
		dir, err := os.MkdirTemp("", "komari-public-dist-*")
		if err != nil {
			sharedDistErr = err
			return
		}
		if err := extractDistArchive(embeddedDistArchive, dir); err != nil {
			sharedDistErr = err
			_ = os.RemoveAll(dir)
			return
		}
		sharedDistPath = dir
	})
	if sharedDistErr != nil {
		t.Fatalf("extract embedded dist: %v", sharedDistErr)
	}
	return sharedDistPath
}

func TestEmbeddedDistDoesNotEmbedRawFiles(t *testing.T) {
	if _, err := PublicFS.ReadFile("defaultTheme/dist/index.html"); err == nil {
		t.Fatal("PublicFS still embeds the raw frontend files")
	}
	content, err := os.ReadFile(filepath.Join(extractSharedDist(t), IndexFile))
	if err != nil || len(content) == 0 {
		t.Fatalf("embedded dist does not contain a non-empty %q", IndexFile)
	}
}

func TestStaticRestrictedDoesNotServeCustomAssetOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldDefaultDistCacheDir := defaultDistCacheDir
	defaultDistCacheDir = extractSharedDist(t)
	t.Cleanup(func() {
		defaultDistCacheDir = oldDefaultDistCacheDir
	})
	t.Chdir(t.TempDir())
	assetPath := filepath.Join("data", "theme", "custom", "dist", "assets")
	if err := os.MkdirAll(assetPath, 0o755); err != nil {
		t.Fatalf("create custom theme asset directory: %v", err)
	}
	const assetName = "about-D4JKo971.css"
	if err := os.WriteFile(filepath.Join(assetPath, assetName), []byte("custom override"), 0o644); err != nil {
		t.Fatalf("write custom theme asset: %v", err)
	}

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open config db: %v", err)
	}
	config.SetDb(db)
	if err := config.Set(config.ThemeKey, "custom"); err != nil {
		t.Fatalf("set custom theme: %v", err)
	}

	router := gin.New()
	StaticRestricted(router.Group("/"), func(handlers ...gin.HandlerFunc) {
		router.NoRoute(handlers...)
	})
	for _, requestPath := range []string{"/assets/" + assetName} {
		request := httptest.NewRequest("GET", requestPath, nil)
		recorder := httptest.NewRecorder()
		router.ServeHTTP(recorder, request)
		if recorder.Code != 200 {
			t.Fatalf("restricted asset %s status = %d, want 200", requestPath, recorder.Code)
		}
		body, err := io.ReadAll(recorder.Result().Body)
		if err != nil {
			t.Fatalf("read restricted asset %s: %v", requestPath, err)
		}
		if string(body) == "custom override" {
			t.Fatalf("restricted listener served a custom theme asset override for %s", requestPath)
		}
	}

	indexRequest := httptest.NewRequest("GET", "/database-recovery", nil)
	indexRecorder := httptest.NewRecorder()
	router.ServeHTTP(indexRecorder, indexRequest)
	indexBody, err := io.ReadAll(indexRecorder.Result().Body)
	if err != nil {
		t.Fatalf("read restricted index: %v", err)
	}
	if strings.Contains(string(indexBody), `vite-plugin-pwa:register-sw`) {
		t.Fatal("restricted index still registers a service worker")
	}
}

func TestPrepareDefaultDistWarmSkipAndRepair(t *testing.T) {
	dir := t.TempDir()
	oldDir := defaultDistCacheDir
	defaultDistCacheDir = dir
	t.Cleanup(func() { defaultDistCacheDir = oldDir })

	if err := PrepareDefaultDist(); err != nil {
		t.Fatalf("cold PrepareDefaultDist() error = %v", err)
	}
	stampPath := filepath.Join(dir, distStampFile)
	stampBytes, err := os.ReadFile(stampPath)
	if err != nil || len(stampBytes) == 0 {
		t.Fatalf("expected non-empty %s after cold extract, got err=%v", distStampFile, err)
	}

	// Sentinel file in cache dir proves warm PrepareDefaultDist skips os.RemoveAll + re-extract.
	sentinel := filepath.Join(dir, ".warm-sentinel")
	if err := os.WriteFile(sentinel, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareDefaultDist(); err != nil {
		t.Fatalf("warm PrepareDefaultDist() error = %v", err)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("warm PrepareDefaultDist() unexpectedly re-extracted (sentinel missing: %v)", err)
	}

	// Removing index.html must force re-extraction even when stamp matches.
	if err := os.Remove(filepath.Join(dir, IndexFile)); err != nil {
		t.Fatal(err)
	}
	if err := PrepareDefaultDist(); err != nil {
		t.Fatalf("repair PrepareDefaultDist() error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, IndexFile)); err != nil {
		t.Fatalf("expected index.html restored after repair: %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("expected re-extraction to clean old dir, sentinel err=%v", err)
	}

	// Mismatched stamp must also trigger re-extraction.
	if err := os.WriteFile(sentinel, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stampPath, []byte("stale-stamp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := PrepareDefaultDist(); err != nil {
		t.Fatalf("mismatch PrepareDefaultDist() error = %v", err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("expected stale stamp to trigger re-extraction, sentinel err=%v", err)
	}
}

func TestStaticServeContentHeadersAnd304(t *testing.T) {
	gin.SetMode(gin.TestMode)
	oldDir := defaultDistCacheDir
	distDir := extractSharedDist(t)
	defaultDistCacheDir = distDir
	t.Cleanup(func() { defaultDistCacheDir = oldDir })
	t.Chdir(t.TempDir())

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open config db: %v", err)
	}
	config.SetDb(db)

	r := gin.New()
	Static(r.Group("/"), func(handlers ...gin.HandlerFunc) {
		r.NoRoute(handlers...)
	})

	assetPath := findLargestJSAsset(t, distDir)
	req := httptest.NewRequest(http.MethodGet, assetPath, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", assetPath, rec.Code)
	}
	if gotCC := rec.Header().Get("Cache-Control"); gotCC != "public, max-age=31536000, immutable" {
		t.Fatalf("hashed asset Cache-Control = %q, want immutable", gotCC)
	}
	lastMod := rec.Header().Get("Last-Modified")
	if lastMod == "" {
		t.Fatal("expected Last-Modified header from http.ServeContent")
	}

	// Conditional request with If-Modified-Since must return 304 Not Modified.
	condReq := httptest.NewRequest(http.MethodGet, assetPath, nil)
	condReq.Header.Set("If-Modified-Since", lastMod)
	condRec := httptest.NewRecorder()
	r.ServeHTTP(condRec, condReq)
	if condRec.Code != http.StatusNotModified {
		t.Fatalf("conditional GET %s status = %d, want 304", assetPath, condRec.Code)
	}

	// index.html must NOT have immutable Cache-Control.
	idxReq := httptest.NewRequest(http.MethodGet, "/", nil)
	idxRec := httptest.NewRecorder()
	r.ServeHTTP(idxRec, idxReq)
	if idxRec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", idxRec.Code)
	}
	if cc := idxRec.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Fatalf("index.html unexpectedly marked immutable: %q", cc)
	}

	// Custom theme override must NOT get immutable Cache-Control.
	customAsset := filepath.Join("data", "theme", "mytheme", "dist", "assets")
	if err := os.MkdirAll(customAsset, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customAsset, "custom-123.js"), []byte("console.log(1);"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := config.Set(config.ThemeKey, "mytheme"); err != nil {
		t.Fatal(err)
	}
	custReq := httptest.NewRequest(http.MethodGet, "/assets/custom-123.js", nil)
	custRec := httptest.NewRecorder()
	r.ServeHTTP(custRec, custReq)
	if custRec.Code != http.StatusOK {
		t.Fatalf("custom theme asset status = %d, want 200", custRec.Code)
	}
	if cc := custRec.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Fatalf("custom theme override unexpectedly marked immutable: %q", cc)
	}
	// Sanity check: Last-Modified parses as HTTP time.
	if _, err := time.Parse(http.TimeFormat, lastMod); err != nil {
		t.Fatalf("invalid Last-Modified %q: %v", lastMod, err)
	}
}
