package filemanager

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestUploadSessionLimitAndRelease(t *testing.T) {
	resetUploadSessionsForTest()
	t.Cleanup(resetUploadSessionsForTest)

	sessions := make([]*uploadSession, 0, maxConcurrentUploads)
	for index := 0; index < maxConcurrentUploads; index++ {
		session, created, err := acquireUploadSession("", "client", "/tmp/file", 100, 0)
		if err != nil || !created {
			t.Fatalf("create session %d: created=%v err=%v", index, created, err)
		}
		sessions = append(sessions, session)
	}
	if _, _, err := acquireUploadSession("", "client", "/tmp/extra", 100, 0); !errors.Is(err, ErrTooManyUploads) {
		t.Fatalf("fifth session error = %v, want %v", err, ErrTooManyUploads)
	}

	finishUploadSession(sessions[0])
	if _, created, err := acquireUploadSession("", "client", "/tmp/reused", 100, 0); err != nil || !created {
		t.Fatalf("slot was not released: created=%v err=%v", created, err)
	}
}

func TestUploadSessionMustMatchRequest(t *testing.T) {
	resetUploadSessionsForTest()
	t.Cleanup(resetUploadSessionsForTest)

	session, _, err := acquireUploadSession("", "client-a", "/tmp/file", 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := acquireUploadSession(session.ID, "client-b", "/tmp/file", 100, 0); err == nil {
		t.Fatal("session accepted a different client")
	}
	if _, _, err := acquireUploadSession(session.ID, "client-a", "/tmp/other", 100, 0); err == nil {
		t.Fatal("session accepted a different path")
	}
	if _, _, err := acquireUploadSession(session.ID, "client-a", "/tmp/file", 101, 0); err == nil {
		t.Fatal("session accepted a different size")
	}
	if _, _, err := acquireUploadSession(session.ID, "client-a", "", 0, 0); err != nil {
		t.Fatalf("continuation request was rejected: %v", err)
	}
}

func TestParseSingleByteRange(t *testing.T) {
	tests := []struct {
		name       string
		header     string
		size       int64
		start, end int64
		ok         bool
	}{
		{name: "closed", header: "bytes=2-5", size: 10, start: 2, end: 5, ok: true},
		{name: "open", header: "bytes=7-", size: 10, start: 7, end: 9, ok: true},
		{name: "suffix", header: "bytes=-3", size: 10, start: 7, end: 9, ok: true},
		{name: "clamped", header: "bytes=8-99", size: 10, start: 8, end: 9, ok: true},
		{name: "multiple", header: "bytes=0-1,4-5", size: 10, ok: false},
		{name: "outside", header: "bytes=10-", size: 10, ok: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			start, end, ok := parseSingleByteRange(test.header, test.size)
			if ok != test.ok || (ok && (start != test.start || end != test.end)) {
				t.Fatalf("parseSingleByteRange(%q, %d) = %d-%d, %v", test.header, test.size, start, end, ok)
			}
		})
	}
}

func TestIfRangeAllowsRange(t *testing.T) {
	modifiedAt := time.Date(2026, time.August, 28, 12, 0, 0, 123456789, time.UTC)
	etag := `"100-200"`
	date := modifiedAt.Format(http.TimeFormat)

	for _, test := range []struct {
		name  string
		value string
		allow bool
	}{
		{name: "missing", value: "", allow: true},
		{name: "matching etag", value: etag, allow: true},
		{name: "matching date", value: date, allow: true},
		{name: "stale date", value: modifiedAt.Add(-time.Minute).Format(http.TimeFormat), allow: false},
		{name: "invalid", value: "not-a-validator", allow: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ifRangeAllowsRange(test.value, etag, modifiedAt); got != test.allow {
				t.Fatalf("ifRangeAllowsRange(%q) = %v, want %v", test.value, got, test.allow)
			}
		})
	}
}

func TestFormatDownloadContentDisposition(t *testing.T) {
	regular := formatDownloadContentDisposition("inline", "中文 文档.docx", false)
	if !strings.Contains(regular, "filename=download.docx") {
		t.Fatalf("regular disposition = %q, want an ASCII fallback", regular)
	}
	if !strings.Contains(regular, "filename*=UTF-8''") {
		t.Fatalf("regular disposition = %q, want an RFC 5987 filename", regular)
	}

	office := formatDownloadContentDisposition("inline", "中文 文档.docx", true)
	if !strings.Contains(office, "filename=download.docx") {
		t.Fatalf("Office disposition = %q, want an ASCII fallback", office)
	}
	if strings.Contains(office, "filename*=") {
		t.Fatalf("Office disposition = %q, must not include filename*", office)
	}
}

func TestRespondTransferErrorMarksUnsupportedAgentAsNonRetryable(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "/file", nil)
	respondTransferError(context, errors.New("unsupported file operation: upload_stream"))
	if recorder.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusNotImplemented)
	}
	if len(context.Errors) == 0 {
		t.Fatal("transfer error was not recorded in gin context")
	}
}

func TestRespondTransferErrorPreservesPayloadTooLarge(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodPost, "/file", nil)
	respondTransferError(context, errors.New("download_stream: file transfer endpoint returned 413 Request Entity Too Large"))
	if recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusRequestEntityTooLarge)
	}
}

func TestNextReducedTransferChunkSize(t *testing.T) {
	megabyte := int64(1024 * 1024)
	tests := []struct {
		name   string
		failed int64
		upper  int64
		want   int64
		wantOK bool
	}{
		{name: "default", failed: 25 * megabyte, upper: 25 * megabyte, want: 13 * megabyte, wantOK: true},
		{name: "second probe", failed: 13 * megabyte, upper: 25 * megabyte, want: 7 * megabyte, wantOK: true},
		{name: "floor", failed: 2 * megabyte, upper: 2 * megabyte, want: megabyte, wantOK: true},
		{name: "already at floor", failed: megabyte, upper: megabyte, wantOK: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := nextReducedTransferChunkSize(test.failed, test.upper)
			if ok != test.wantOK || (ok && got != test.want) {
				t.Fatalf("nextReducedTransferChunkSize(%d, %d) = %d, %v; want %d, %v", test.failed, test.upper, got, ok, test.want, test.wantOK)
			}
		})
	}
}

func TestDownloadChunkSizeRequestUsesSaferCachedValue(t *testing.T) {
	downloadChunkMu.Lock()
	downloadChunkSizes = map[string]int64{"client": 4 * 1024 * 1024}
	downloadChunkMu.Unlock()
	t.Cleanup(func() {
		downloadChunkMu.Lock()
		downloadChunkSizes = make(map[string]int64)
		downloadChunkMu.Unlock()
	})
	gin.SetMode(gin.TestMode)
	request := httptest.NewRequest(http.MethodGet, "/file?chunk_size=26214400", nil)
	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	context.Request = request
	if got, want := downloadChunkSizeForRequest(context, "client"), int64(4*1024*1024); got != want {
		t.Fatalf("download chunk size = %d, want %d", got, want)
	}
}

func resetUploadSessionsForTest() {
	uploadMu.Lock()
	uploadSessions = make(map[string]*uploadSession)
	for len(uploadSlots) > 0 {
		<-uploadSlots
	}
	uploadMu.Unlock()
}

func resetPreviewTokensForTest() {
	previewTokenMu.Lock()
	previewTokens = make(map[string]previewToken)
	previewTokenMu.Unlock()
}

func TestCreateAndLookupTransferTokenDefaultsAndValidation(t *testing.T) {
	resetPreviewTokensForTest()
	t.Cleanup(resetPreviewTokensForTest)

	if previewTokenTTL != 30*time.Minute || uploadSessionTTL != 30*time.Minute {
		t.Fatalf("previewTokenTTL=%s uploadSessionTTL=%s, want both 30m", previewTokenTTL, uploadSessionTTL)
	}

	dl, err := CreateTransferToken("node-1", "/var/log/app.log", "", 0, "user-1")
	if err != nil {
		t.Fatalf("CreateTransferToken download default failed: %v", err)
	}
	if dl.Action != "download" {
		t.Fatalf("default action = %q, want download", dl.Action)
	}
	if dl.ExpiresIn != 1800 {
		t.Fatalf("default expires_in = %d, want 1800", dl.ExpiresIn)
	}

	gotDL, ok := lookupPreviewToken("node-1", dl.Token)
	if !ok || gotDL.Path != "/var/log/app.log" || gotDL.Action != "download" || gotDL.Actor != "user-1" {
		t.Fatalf("lookupPreviewToken download got %+v, ok=%v", gotDL, ok)
	}
	if _, wrongNode := lookupPreviewToken("node-2", dl.Token); wrongNode {
		t.Fatal("token unexpectedly matched wrong client UUID")
	}

	up, err := CreateTransferToken("node-1", "/tmp/big.bin", "upload", 45*time.Minute, "api:key1")
	if err != nil {
		t.Fatalf("CreateTransferToken upload custom TTL failed: %v", err)
	}
	if up.Action != "upload" || up.ExpiresIn != 2700 {
		t.Fatalf("unexpected upload token info: %+v", up)
	}

	if _, err := CreateTransferToken("node-1", "/tmp/a", "delete", 0, ""); err == nil {
		t.Fatal("expected error for invalid action")
	}
	if _, err := CreateTransferToken("node-1", "/tmp/a", "upload", 5*time.Second, ""); err == nil {
		t.Fatal("expected error for ttl below minimum")
	}
	if _, err := CreateTransferToken("node-1", "/tmp/a", "upload", 48*time.Hour, ""); err == nil {
		t.Fatal("expected error for ttl above maximum")
	}
}

func TestPreviewUploadEnforcesTokenActionAndPath(t *testing.T) {
	resetPreviewTokensForTest()
	t.Cleanup(resetPreviewTokensForTest)
	gin.SetMode(gin.TestMode)

	dl, err := CreateTransferToken("node-1", "/tmp/read.txt", "download", 0, "user-1")
	if err != nil {
		t.Fatalf("CreateTransferToken failed: %v", err)
	}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Params = gin.Params{{Key: "uuid", Value: "node-1"}}
	c.Request = httptest.NewRequest(http.MethodPost, "/api/preview/client/node-1/file/upload?preview_token="+dl.Token+"&operation=init", strings.NewReader(`{"size":10}`))
	PreviewUpload(c)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("download token used for upload returned status %d, want 403", rec.Code)
	}

	up, err := CreateTransferToken("node-1", "/tmp/write.txt", "upload", 0, "user-1")
	if err != nil {
		t.Fatalf("CreateTransferToken upload failed: %v", err)
	}
	rec2 := httptest.NewRecorder()
	c2, _ := gin.CreateTestContext(rec2)
	c2.Params = gin.Params{{Key: "uuid", Value: "node-1"}}
	c2.Request = httptest.NewRequest(http.MethodPost, "/api/preview/client/node-1/file/upload?preview_token="+up.Token+"&operation=init", strings.NewReader(`{"path":"/tmp/other.txt","size":10}`))
	c2.Request.Header.Set("Content-Type", "application/json")
	PreviewUpload(c2)
	if rec2.Code != http.StatusForbidden {
		t.Fatalf("mismatched path in upload init returned status %d, want 403", rec2.Code)
	}

	// Empty chunked body (ContentLength == -1) with query size should succeed.
	resetUploadSessionsForTest()
	t.Cleanup(resetUploadSessionsForTest)
	rec3 := httptest.NewRecorder()
	c3, _ := gin.CreateTestContext(rec3)
	c3.Params = gin.Params{{Key: "uuid", Value: "node-1"}}
	req3 := httptest.NewRequest(http.MethodPost, "/api/preview/client/node-1/file/upload?preview_token="+up.Token+"&operation=init&size=1024", io.NopCloser(strings.NewReader("")))
	req3.ContentLength = -1
	c3.Request = req3
	PreviewUpload(c3)
	if rec3.Code != http.StatusOK || !strings.Contains(rec3.Body.String(), "upload_id") {
		t.Fatalf("chunked empty-body init returned status %d: %s", rec3.Code, rec3.Body.String())
	}

	// Explicit ttl_seconds=0 on CreatePreviewToken must be rejected with 400.
	rec4 := httptest.NewRecorder()
	c4, _ := gin.CreateTestContext(rec4)
	c4.Params = gin.Params{{Key: "uuid", Value: "node-1"}}
	c4.Request = httptest.NewRequest(http.MethodGet, "/api/admin/client/node-1/file/preview-token?path=/tmp/a&ttl_seconds=0", nil)
	CreatePreviewToken(c4)
	if rec4.Code != http.StatusBadRequest {
		t.Fatalf("CreatePreviewToken ttl_seconds=0 returned status %d, want 400", rec4.Code)
	}
}

func TestUploadIDPathTraversalRejectedAndCannotDeleteJSON(t *testing.T) {
	resetUploadSessionsForTest()
	resetPreviewTokensForTest()
	t.Cleanup(resetUploadSessionsForTest)
	t.Cleanup(resetPreviewTokensForTest)
	gin.SetMode(gin.TestMode)

	// Isolate working directory so relative data/.uploading lives inside t.TempDir().
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	tmpDir := t.TempDir()
	if err := os.Chdir(tmpDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	// Create a sensitive JSON file outside data/.uploading (no expires_at field).
	victimPath := filepath.Join(tmpDir, "data", "victim-config.json")
	if err := os.MkdirAll(filepath.Dir(victimPath), 0755); err != nil {
		t.Fatalf("mkdir data: %v", err)
	}
	if err := os.WriteFile(victimPath, []byte(`{"name":"do-not-delete"}`), 0600); err != nil {
		t.Fatalf("write victim json: %v", err)
	}

	traversalIDs := []string{
		"/../../victim-config",
		"../../victim-config",
		"../victim-config",
		"not-a-uuid",
		"00000000-0000-0000-0000-000000000000/../../victim-config",
		"URN:UUID:550e8400-e29b-41d4-a716-446655440000",
	}
	for _, badID := range traversalIDs {
		if _, err := uploadSessionPath(badID); err == nil {
			t.Fatalf("uploadSessionPath(%q) unexpectedly succeeded", badID)
		}
		if _, err := loadUploadSession(badID); !errors.Is(err, ErrUnknownToken) {
			t.Fatalf("loadUploadSession(%q) err = %v, want ErrUnknownToken", badID, err)
		}
		removeUploadSessionState(badID)
		if _, _, err := acquireUploadSession(badID, "node-1", "/tmp/a", 0, 0); !errors.Is(err, ErrUnknownToken) {
			t.Fatalf("acquireUploadSession(%q) err = %v, want ErrUnknownToken", badID, err)
		}
	}

	// Also verify HTTP handlers (admin Upload and scoped PreviewUpload) return 400 and never delete victimPath.
	upToken, err := CreateTransferToken("node-1", "/tmp/target.bin", "upload", 0, "user-1")
	if err != nil {
		t.Fatalf("CreateTransferToken: %v", err)
	}
	httpCases := []struct {
		name    string
		handler func(*gin.Context)
		url     string
		body    string
	}{
		{
			name:    "admin chunk traversal",
			handler: Upload,
			url:     "/api/admin/client/node-1/file/upload?operation=chunk&chunk_index=0&upload_id=/../../victim-config",
		},
		{
			name:    "admin merge traversal",
			handler: Upload,
			url:     "/api/admin/client/node-1/file/upload?operation=merge",
			body:    `{"upload_id":"/../../victim-config"}`,
		},
		{
			name:    "admin cancel traversal",
			handler: Upload,
			url:     "/api/admin/client/node-1/file/upload?operation=cancel&upload_id=/../../victim-config",
		},
		{
			name:    "preview upload cancel traversal",
			handler: PreviewUpload,
			url:     "/api/preview/client/node-1/file/upload?preview_token=" + upToken.Token + "&operation=cancel&upload_id=/../../victim-config",
		},
	}
	for _, tc := range httpCases {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Params = gin.Params{{Key: "uuid", Value: "node-1"}}
		c.Request = httptest.NewRequest(http.MethodPost, tc.url, strings.NewReader(tc.body))
		if tc.body != "" {
			c.Request.Header.Set("Content-Type", "application/json")
		}
		tc.handler(c)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s returned status %d (%s), want 400", tc.name, rec.Code, rec.Body.String())
		}
	}

	if _, err := os.Stat(victimPath); err != nil {
		t.Fatalf("victim JSON file was removed or altered: %v", err)
	}
}
