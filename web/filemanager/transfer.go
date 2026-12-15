package filemanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/komari-monitor/komari/database/auditlog"
	logger "github.com/komari-monitor/komari/utils/log"
	"github.com/komari-monitor/komari/web/api"
)

const (
	DefaultTransferChunkSize    int64 = 25 * 1024 * 1024
	MinTransferChunkSize        int64 = 1 * 1024 * 1024
	MaxTransferChunkSize        int64 = 128 * 1024 * 1024
	MaxUploadSize               int64 = 8 * 1024 * 1024 * 1024
	downloadChunkSizeContextKey       = "filemanager.download_chunk_size"
	uploadSessionTTL                  = 30 * time.Minute
	previewTokenTTL                   = 30 * time.Minute
	minTransferTokenTTL               = 10 * time.Second
	maxTransferTokenTTL               = 24 * time.Hour
	maxConcurrentUploads              = 4
	MaxRPCFileReadBytes         int64 = 1 * 1024 * 1024
	DefaultRPCFileReadBytes     int64 = 64 * 1024
	MaxRPCFileWriteBytes        int64 = 4 * 1024 * 1024
)

var ErrTooManyUploads = errors.New("too many concurrent uploads")

type uploadSession struct {
	mu         sync.Mutex
	ID         string
	UUID       string
	Path       string
	Size       int64
	ChunkSize  int64
	NextOffset int64
	ExpiresAt  time.Time
	slotHeld   bool
}

type previewToken struct {
	ClientUUID string
	Path       string
	Action     string
	Actor      string
	ExpiresAt  time.Time
}

// TransferTokenInfo describes a short-lived scoped upload or download token.
type TransferTokenInfo struct {
	Token      string    `json:"token"`
	Action     string    `json:"action"`
	ClientUUID string    `json:"uuid"`
	Path       string    `json:"path"`
	ExpiresIn  int       `json:"expires_in"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type downloadResponseOptions struct {
	// Filename is an optional ASCII-safe name used by external preview
	// services. It never affects which remote file is read.
	Filename string
	// OfficeCompatible omits the RFC 5987 filename* parameter. Some versions
	// of Office Online fail to consume a response that only exposes a UTF-8
	// filename for a non-ASCII document name.
	OfficeCompatible bool
}

var (
	uploadMu           sync.Mutex
	uploadSessions     = make(map[string]*uploadSession)
	uploadSlots        = make(chan struct{}, maxConcurrentUploads)
	cleanupOnce        sync.Once
	previewTokenMu     sync.Mutex
	previewTokens      = make(map[string]previewToken)
	downloadChunkMu    sync.RWMutex
	downloadChunkSizes = make(map[string]int64)
)

func cachedDownloadChunkSize(clientUUID string) int64 {
	if clientUUID == "" {
		return DefaultTransferChunkSize
	}
	downloadChunkMu.RLock()
	size := downloadChunkSizes[clientUUID]
	downloadChunkMu.RUnlock()
	if size < MinTransferChunkSize || size > MaxTransferChunkSize {
		return DefaultTransferChunkSize
	}
	return size
}

func downloadChunkSizeForRequest(c *gin.Context, clientUUID string) int64 {
	size := cachedDownloadChunkSize(clientUUID)
	requested := strings.TrimSpace(c.Query("chunk_size"))
	if requested == "" {
		return size
	}
	value, err := strconv.ParseInt(requested, 10, 64)
	if err == nil && value >= MinTransferChunkSize && value <= MaxTransferChunkSize {
		// Keep the safer value when the browser and Server have learned
		// different limits (for example after a process restart).
		return min(size, value)
	}
	return size
}

func rememberDownloadChunkSize(clientUUID string, size int64) {
	if clientUUID == "" || size < MinTransferChunkSize || size > MaxTransferChunkSize {
		return
	}
	downloadChunkMu.Lock()
	if existing := downloadChunkSizes[clientUUID]; existing >= MinTransferChunkSize && existing < size {
		downloadChunkMu.Unlock()
		return
	}
	if downloadChunkSizes == nil {
		downloadChunkSizes = make(map[string]int64)
	}
	downloadChunkSizes[clientUUID] = size
	downloadChunkMu.Unlock()
}

type persistedUploadSession struct {
	ID         string    `json:"id"`
	UUID       string    `json:"uuid"`
	Path       string    `json:"path"`
	Size       int64     `json:"size"`
	ChunkSize  int64     `json:"chunk_size"`
	NextOffset int64     `json:"next_offset"`
	ExpiresAt  time.Time `json:"expires_at"`
}

func uploadSessionDir() string {
	return filepath.Join("data", ".uploading")
}

func validUploadSessionID(id string) bool {
	if id == "" {
		return false
	}
	parsed, err := uuid.Parse(id)
	return err == nil && parsed.String() == id
}

func uploadSessionPath(id string) (string, error) {
	if !validUploadSessionID(id) {
		return "", ErrUnknownToken
	}
	baseDir, err := filepath.Abs(uploadSessionDir())
	if err != nil {
		return "", err
	}
	candidate, err := filepath.Abs(filepath.Join(baseDir, ".komari-upload-"+id+".json"))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(baseDir, candidate)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || strings.ContainsAny(rel, `/\`) {
		return "", ErrUnknownToken
	}
	return candidate, nil
}

func Upload(c *gin.Context) {
	cleanupOnce.Do(startUploadCleanup)

	clientUUID := c.Param("uuid")
	operation := strings.TrimSpace(c.Query("operation"))
	if c.Request.Method == http.MethodPut || operation == "direct" {
		targetPath := strings.TrimSpace(c.Query("path"))
		if clientUUID == "" || targetPath == "" {
			api.RespondError(c, http.StatusBadRequest, "uuid and path are required")
			return
		}
		directUploadFile(c, clientUUID, targetPath)
		return
	}
	if operation == "" {
		operation = "init"
	}
	switch operation {
	case "init":
		initRemoteUpload(c, clientUUID)
	case "chunk":
		uploadRemoteChunkForPath(c, clientUUID, "")
	case "merge":
		mergeRemoteUploadForPath(c, clientUUID, "")
	case "cancel":
		cancelUploadForPath(c, clientUUID, "")
	default:
		api.RespondError(c, http.StatusNotFound, "unknown upload operation")
	}
}

func initRemoteUpload(c *gin.Context, clientUUID string) {
	var request struct {
		Path      string `json:"path" binding:"required"`
		Size      int64  `json:"size"`
		ChunkSize int64  `json:"chunk_size"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		api.RespondError(c, http.StatusBadRequest, fmt.Sprintf("invalid request: %v", err))
		return
	}
	initRemoteUploadForPath(c, clientUUID, request.Path, request.Size, request.ChunkSize)
}

func initRemoteUploadForPath(c *gin.Context, clientUUID, targetPath string, size, requestedChunkSize int64) {
	targetPath = strings.TrimSpace(targetPath)
	if targetPath == "" {
		api.RespondError(c, http.StatusBadRequest, "path is required")
		return
	}
	if size < 0 || size > MaxUploadSize {
		api.RespondError(c, http.StatusBadRequest, fmt.Sprintf("size must be between 0 and %d bytes", MaxUploadSize))
		return
	}
	chunkSize := requestedChunkSize
	if chunkSize == 0 {
		chunkSize = DefaultTransferChunkSize
	}
	if chunkSize <= 0 || chunkSize > MaxTransferChunkSize {
		api.RespondError(c, http.StatusBadRequest, fmt.Sprintf("chunk_size must be between 1 and %d bytes", MaxTransferChunkSize))
		return
	}
	if size == 0 {
		_, err := Call(c.Request.Context(), clientUUID, "create", map[string]any{
			"path": targetPath,
		}, CallOptions{Timeout: 60 * time.Second})
		if err != nil {
			respondTransferError(c, err)
			return
		}
		auditFileTransfer(c, "upload", clientUUID, targetPath, 0)
		api.RespondSuccess(c, gin.H{"complete": true, "chunk_size": chunkSize})
		return
	}

	session, _, err := acquireUploadSession("", clientUUID, targetPath, size, 0)
	if err != nil {
		respondTransferError(c, err)
		return
	}
	session.mu.Lock()
	session.ChunkSize = chunkSize
	saveUploadSession(session)
	session.mu.Unlock()
	api.RespondSuccess(c, gin.H{
		"upload_id":        session.ID,
		"chunk_size":       chunkSize,
		"chunk_count":      uploadChunkCount(size, chunkSize),
		"next_offset":      0,
		"next_chunk_index": 0,
		"complete":         false,
	})
}

func uploadRemoteChunk(c *gin.Context, clientUUID string) {
	uploadRemoteChunkForPath(c, clientUUID, "")
}

func uploadRemoteChunkForPath(c *gin.Context, clientUUID, requiredPath string) {
	uploadRemoteChunkStream(c, clientUUID, requiredPath)
}

func uploadRemoteChunkStream(c *gin.Context, clientUUID, requiredPath string) {
	uploadID := strings.TrimSpace(c.Query("upload_id"))
	if uploadID == "" {
		uploadID = strings.TrimSpace(c.GetHeader("X-Komari-Upload-ID"))
	}
	indexValue := strings.TrimSpace(c.Query("chunk_index"))
	if indexValue == "" {
		indexValue = strings.TrimSpace(c.GetHeader("X-Komari-Chunk-Index"))
	}
	index, err := strconv.ParseInt(indexValue, 10, 64)
	if err != nil {
		logger.Warnf("file-transfer", "upload chunk has invalid chunk_index client=%s upload_id=%q value=%q: %v", clientUUID, uploadID, indexValue, err)
		api.RespondError(c, http.StatusBadRequest, "chunk_index must be an integer")
		return
	}
	if uploadID == "" {
		logger.Warnf("file-transfer", "upload chunk missing upload_id client=%s", clientUUID)
		api.RespondError(c, http.StatusBadRequest, "upload_id is required")
		return
	}
	if !validUploadSessionID(uploadID) {
		logger.Warnf("file-transfer", "upload chunk has invalid upload_id client=%s upload_id=%q", clientUUID, uploadID)
		api.RespondError(c, http.StatusBadRequest, "invalid upload_id")
		return
	}

	session, _, err := acquireUploadSession(uploadID, clientUUID, requiredPath, 0, 0)
	if err != nil {
		logger.Errorf("file-transfer", "upload chunk session lookup failed client=%s upload_id=%q: %v", clientUUID, uploadID, err)
		respondTransferError(c, err)
		return
	}
	session.mu.Lock()
	chunkSize := session.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultTransferChunkSize
	}
	if chunkSize > MaxTransferChunkSize {
		session.mu.Unlock()
		api.RespondError(c, http.StatusBadRequest, "upload session chunk size exceeds the maximum")
		return
	}
	chunkCount := uploadChunkCount(session.Size, chunkSize)
	if index < 0 || index >= chunkCount {
		session.mu.Unlock()
		api.RespondError(c, http.StatusBadRequest, "invalid chunk index")
		return
	}
	offset := index * chunkSize
	expectedSize := min(chunkSize, session.Size-offset)
	targetPath := session.Path
	sessionSize := session.Size
	sessionID := session.ID
	// A raw stream can legitimately stay open longer than the normal idle
	// session TTL on a slow uplink. Keep the persisted session alive for at
	// least the duration allowed for this transfer.
	session.ExpiresAt = time.Now().Add(streamCallTimeout)
	saveUploadSession(session)
	session.mu.Unlock()

	if c.Request.ContentLength >= 0 && c.Request.ContentLength != expectedSize {
		logger.Warnf("file-transfer", "upload chunk content length mismatch client=%s upload_id=%s chunk=%d got=%d want=%d", clientUUID, uploadID, index, c.Request.ContentLength, expectedSize)
		api.RespondError(c, http.StatusBadRequest, fmt.Sprintf("chunk %d has size %d, want %d", index, c.Request.ContentLength, expectedSize))
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, expectedSize+1)
	transfer, transferErr := newStreamTransfer(c.Request.Context(), clientUUID, streamUploadDirection, expectedSize)
	if transferErr != nil {
		logger.Errorf("file-transfer", "upload chunk relay allocation failed client=%s upload_id=%s chunk=%d size=%d: %v", clientUUID, uploadID, index, expectedSize, transferErr)
		respondTransferError(c, transferErr)
		return
	}
	defer transfer.close(nil)

	args := map[string]any{
		"path":           targetPath,
		"offset":         offset,
		"chunk_index":    index,
		"chunk_count":    chunkCount,
		"total_size":     sessionSize,
		"chunk_size":     chunkSize,
		"upload_id":      sessionID,
		"first":          index == 0,
		"final":          false,
		"transfer_id":    transfer.id,
		"transfer_token": transfer.token,
	}
	ctx, cancel := context.WithCancel(c.Request.Context())
	defer cancel()
	callDone := make(chan error, 1)
	go func() {
		_, callErr := Call(ctx, clientUUID, "upload_stream", args, CallOptions{Timeout: streamCallTimeout})
		callDone <- callErr
	}()

	bodyDone := make(chan streamCopyResult, 1)
	go func() {
		written, copyErr := copyExactStream(transfer.writer, c.Request.Body, expectedSize, false, nil)
		if copyErr == nil && written != expectedSize {
			copyErr = fmt.Errorf("upload body ended after %d of %d bytes", written, expectedSize)
		}
		if copyErr != nil {
			_ = transfer.writer.CloseWithError(copyErr)
		} else {
			_ = transfer.writer.Close()
		}
		bodyDone <- streamCopyResult{bytes: written, err: copyErr}
	}()

	var bodyResult streamCopyResult
	var callErr error
	bodyFinished, callFinished := false, false
	contextDone := c.Request.Context().Done()
	for !bodyFinished || !callFinished {
		select {
		case bodyResult = <-bodyDone:
			bodyFinished = true
			if bodyResult.err != nil {
				cancel()
				transfer.close(bodyResult.err)
			}
		case callErr = <-callDone:
			callFinished = true
			if callErr != nil {
				cancel()
				_ = c.Request.Body.Close()
				transfer.close(callErr)
			}
		case <-contextDone:
			cancel()
			_ = c.Request.Body.Close()
			transfer.close(c.Request.Context().Err())
			contextDone = nil
		}
	}
	if callErr != nil {
		// Closing the relay when the Agent fails can make the browser-side
		// copier report io.ErrClosedPipe. Preserve the Agent's original error;
		// it usually contains the useful HTTP status/body (for example a
		// proxy's 413) that would otherwise be hidden behind a generic 502.
		if bodyResult.err != nil {
			logger.Errorf("file-transfer", "upload chunk agent stream failed client=%s upload_id=%s chunk=%d offset=%d size=%d (body relay also failed after %d bytes: %v): %v", clientUUID, uploadID, index, offset, expectedSize, bodyResult.bytes, bodyResult.err, callErr)
		} else {
			logger.Errorf("file-transfer", "upload chunk agent stream failed client=%s upload_id=%s chunk=%d offset=%d size=%d: %v", clientUUID, uploadID, index, offset, expectedSize, callErr)
		}
		session.mu.Lock()
		saveUploadSession(session)
		session.mu.Unlock()
		respondTransferError(c, callErr)
		return
	}
	if bodyResult.err != nil {
		logger.Errorf("file-transfer", "upload chunk body relay failed client=%s upload_id=%s chunk=%d bytes=%d want=%d: %v", clientUUID, uploadID, index, bodyResult.bytes, expectedSize, bodyResult.err)
		respondTransferError(c, bodyResult.err)
		return
	}

	session.mu.Lock()
	session.NextOffset = max(session.NextOffset, offset+expectedSize)
	nextOffset := session.NextOffset
	saveUploadSession(session)
	session.mu.Unlock()
	api.RespondSuccess(c, gin.H{
		"received":    true,
		"chunk_index": index,
		"next_offset": nextOffset,
	})
}

func mergeRemoteUpload(c *gin.Context, clientUUID string) {
	mergeRemoteUploadForPath(c, clientUUID, "")
}

func mergeRemoteUploadForPath(c *gin.Context, clientUUID, requiredPath string) {
	var request struct {
		UploadID string `json:"upload_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&request); err != nil {
		api.RespondError(c, http.StatusBadRequest, fmt.Sprintf("invalid request: %v", err))
		return
	}
	request.UploadID = strings.TrimSpace(request.UploadID)
	if !validUploadSessionID(request.UploadID) {
		api.RespondError(c, http.StatusBadRequest, "invalid upload_id")
		return
	}
	session, _, err := acquireUploadSession(request.UploadID, clientUUID, requiredPath, 0, 0)
	if err != nil {
		respondTransferError(c, err)
		return
	}
	session.mu.Lock()
	defer session.mu.Unlock()
	chunkSize := session.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultTransferChunkSize
	}
	_, err = Call(c.Request.Context(), clientUUID, "upload_commit", map[string]any{
		"path":        session.Path,
		"upload_id":   session.ID,
		"chunk_index": uploadChunkCount(session.Size, chunkSize),
		"chunk_count": uploadChunkCount(session.Size, chunkSize),
		"total_size":  session.Size,
		"chunk_size":  chunkSize,
		"offset":      session.Size,
		"first":       false,
		"final":       true,
	}, CallOptions{Timeout: 90 * time.Second})
	if err == nil {
		finishUploadSession(session)
		auditFileTransfer(c, "upload", clientUUID, session.Path, session.Size)
	} else if strings.Contains(err.Error(), "unknown upload session") {
		// A previous merge request may have timed out after the agent renamed the part file.
		raw, statErr := Call(c.Request.Context(), clientUUID, "stat", map[string]any{
			"path": session.Path,
		}, CallOptions{Timeout: 60 * time.Second})
		if statErr == nil {
			var info struct {
				Size int64 `json:"size"`
			}
			if json.Unmarshal(raw, &info) == nil && info.Size == session.Size {
				finishUploadSession(session)
				auditFileTransfer(c, "upload", clientUUID, session.Path, session.Size)
				api.RespondSuccess(c, gin.H{"complete": true})
				return
			}
		}
		saveUploadSession(session)
		respondTransferError(c, err)
		return
	} else {
		saveUploadSession(session)
		respondTransferError(c, err)
		return
	}
	api.RespondSuccess(c, gin.H{"complete": true})
}

func cancelUpload(c *gin.Context, clientUUID string) {
	cancelUploadForPath(c, clientUUID, "")
}

func cancelUploadForPath(c *gin.Context, clientUUID, requiredPath string) {
	id := strings.TrimSpace(c.Query("upload_id"))
	if id == "" {
		// Accept the JSON form used by older web clients as well as the query
		// parameter form used by the current endpoint.
		var request struct {
			UploadID string `json:"upload_id"`
		}
		if err := c.ShouldBindJSON(&request); err == nil {
			id = strings.TrimSpace(request.UploadID)
		}
	}
	if clientUUID == "" || id == "" {
		api.RespondError(c, http.StatusBadRequest, "uuid and upload_id are required")
		return
	}
	if !validUploadSessionID(id) {
		api.RespondError(c, http.StatusBadRequest, "invalid upload_id")
		return
	}
	session, _, err := acquireUploadSession(id, clientUUID, requiredPath, 0, 0)
	if err != nil {
		respondTransferError(c, err)
		return
	}
	_, _ = Call(c.Request.Context(), clientUUID, "upload_cancel", map[string]any{
		"upload_id": id,
		"path":      session.Path,
	}, CallOptions{Timeout: 30 * time.Second})
	session.mu.Lock()
	finishUploadSession(session)
	session.mu.Unlock()
	api.RespondSuccess(c, gin.H{"cancelled": true})
}

func Download(c *gin.Context) {
	clientUUID := c.Param("uuid")
	path := strings.TrimSpace(c.Query("path"))
	if clientUUID == "" || path == "" {
		api.RespondError(c, http.StatusBadRequest, "uuid and path are required")
		return
	}
	downloadFile(c, clientUUID, path, downloadResponseOptions{})
}

func downloadFile(c *gin.Context, clientUUID, path string, options downloadResponseOptions) {
	raw, err := Call(c.Request.Context(), clientUUID, "stat", map[string]any{"path": path}, CallOptions{Timeout: 60 * time.Second})
	if err != nil {
		logger.Errorf("file-transfer", "download stat failed client=%s path=%q: %v", clientUUID, path, err)
		respondTransferError(c, err)
		return
	}
	var info struct {
		Name       string    `json:"name"`
		Size       int64     `json:"size"`
		IsDir      bool      `json:"is_dir"`
		ModifiedAt time.Time `json:"modified_at"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		logger.Errorf("file-transfer", "download stat response invalid client=%s path=%q: %v", clientUUID, path, err)
		api.RespondError(c, http.StatusBadGateway, "invalid file metadata from agent")
		return
	}
	if info.IsDir {
		logger.Warnf("file-transfer", "download rejected for directory client=%s path=%q", clientUUID, path)
		api.RespondError(c, http.StatusBadRequest, "cannot download a directory")
		return
	}
	if info.Size < 0 {
		api.RespondError(c, http.StatusBadGateway, "invalid negative file size from agent")
		return
	}
	etag := fmt.Sprintf("\"%x-%x\"", info.Size, info.ModifiedAt.UnixNano())
	start, end := int64(0), info.Size-1
	partial := false
	if rangeHeader := strings.TrimSpace(c.GetHeader("Range")); rangeHeader != "" && ifRangeAllowsRange(c.GetHeader("If-Range"), etag, info.ModifiedAt) {
		var ok bool
		start, end, ok = parseSingleByteRange(rangeHeader, info.Size)
		if !ok {
			c.Header("Content-Range", fmt.Sprintf("bytes */%d", info.Size))
			api.RespondError(c, http.StatusRequestedRangeNotSatisfiable, "invalid byte range")
			return
		}
		partial = true
	}
	contentLength := int64(0)
	if info.Size > 0 {
		contentLength = end - start + 1
	}

	actualName := info.Name
	if actualName == "" {
		actualName = filepath.Base(path)
	}
	name := actualName
	if options.Filename != "" {
		candidate := filepath.Base(strings.ReplaceAll(options.Filename, "\\", "/"))
		if candidate != "." && candidate != "" && candidate != "/" {
			// The response filename is only a hint for the consumer. Preserve the
			// real extension so MIME detection cannot be changed by the query.
			actualExtension := filepath.Ext(actualName)
			candidateExtension := filepath.Ext(candidate)
			if actualExtension != "" && !strings.EqualFold(candidateExtension, actualExtension) {
				candidate = strings.TrimSuffix(candidate, candidateExtension) + actualExtension
			}
			name = candidate
		}
	}
	disposition := "attachment"
	if c.Query("inline") == "1" || strings.EqualFold(c.Query("inline"), "true") {
		disposition = "inline"
	}
	contentType := mime.TypeByExtension(strings.ToLower(filepath.Ext(actualName)))
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	transferChunkSize := downloadChunkSizeForRequest(c, clientUUID)
	setHeaders := func() {
		headerChunkSize := transferChunkSize
		if value, exists := c.Get(downloadChunkSizeContextKey); exists {
			if requested, ok := value.(int64); ok && requested >= MinTransferChunkSize && requested <= MaxTransferChunkSize {
				headerChunkSize = requested
			}
		}
		c.Header("Content-Type", contentType)
		c.Header("Content-Disposition", formatDownloadContentDisposition(disposition, name, options.OfficeCompatible))
		c.Header("Accept-Ranges", "bytes")
		c.Header("Content-Length", strconv.FormatInt(contentLength, 10))
		c.Header("Content-Encoding", "identity")
		c.Header("Cache-Control", "no-store, no-transform")
		c.Header("X-Accel-Buffering", "no")
		c.Header("X-Komari-Transfer-Chunk-Size", strconv.FormatInt(headerChunkSize, 10))
		c.Header("ETag", etag)
		if !info.ModifiedAt.IsZero() {
			c.Header("Last-Modified", info.ModifiedAt.UTC().Format(http.TimeFormat))
		}
		if partial {
			c.Header("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, info.Size))
			c.Status(http.StatusPartialContent)
		} else {
			c.Status(http.StatusOK)
		}
	}
	if c.Request.Method == http.MethodHead || contentLength == 0 {
		setHeaders()
		rememberDownloadChunkSize(clientUUID, transferChunkSize)
		var extra []string
		if c.Request.Method == http.MethodHead {
			extra = append(extra, "method=HEAD")
		}
		if partial {
			extra = append(extra, fmt.Sprintf("range=%d-%d", start, end))
		}
		auditFileTransfer(c, "download", clientUUID, path, contentLength, extra...)
		return
	}

	// The RPC only opens one short-lived transfer at a time. The actual file
	// bytes are pushed by the Agent through the raw HTTP relay, so no complete
	// chunk is materialized in a Server JSON response.
	committed := false
	commitHeaders := func() {
		if committed {
			return
		}
		setHeaders()
		committed = true
	}
	if err := streamDownloadRelay(c, clientUUID, path, info.Size, info.ModifiedAt, start, contentLength, transferChunkSize, commitHeaders); err != nil {
		logger.Errorf("file-transfer", "download stream failed client=%s path=%q start=%d length=%d file_size=%d committed=%t: %v", clientUUID, path, start, contentLength, info.Size, committed, err)
		if !committed {
			respondTransferError(c, err)
		} else {
			_ = c.Error(err)
		}
		return
	}
	var extra []string
	if partial {
		extra = append(extra, fmt.Sprintf("range=%d-%d", start, end))
	}
	auditFileTransfer(c, "download", clientUUID, path, contentLength, extra...)
}

func ifRangeAllowsRange(value, etag string, modifiedAt time.Time) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if value == etag {
		return true
	}
	if timestamp, err := http.ParseTime(value); err == nil && !modifiedAt.IsZero() {
		return !modifiedAt.UTC().Truncate(time.Second).After(timestamp)
	}
	return false
}

func parseSingleByteRange(value string, size int64) (int64, int64, bool) {
	if size <= 0 || !strings.HasPrefix(strings.ToLower(value), "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(value[len("bytes="):])
	if spec == "" || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	if strings.TrimSpace(parts[0]) == "" {
		suffix, err := strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false
		}
		if suffix > size {
			suffix = size
		}
		return size - suffix, size - 1, true
	}
	start, err := strconv.ParseInt(strings.TrimSpace(parts[0]), 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	end := size - 1
	if strings.TrimSpace(parts[1]) != "" {
		end, err = strconv.ParseInt(strings.TrimSpace(parts[1]), 10, 64)
		if err != nil || end < start {
			return 0, 0, false
		}
		if end >= size {
			end = size - 1
		}
	}
	return start, end, true
}

func CreatePreviewToken(c *gin.Context) {
	clientUUID := c.Param("uuid")
	path := strings.TrimSpace(c.Query("path"))
	if clientUUID == "" || path == "" {
		api.RespondError(c, http.StatusBadRequest, "uuid and path are required")
		return
	}

	action := strings.TrimSpace(c.Query("action"))
	var ttl time.Duration
	if rawTTL := strings.TrimSpace(c.Query("ttl_seconds")); rawTTL != "" {
		parsed, err := strconv.Atoi(rawTTL)
		if err != nil || parsed <= 0 {
			api.RespondError(c, http.StatusBadRequest, "ttl_seconds must be a positive integer")
			return
		}
		ttl = time.Duration(parsed) * time.Second
	}

	info, err := CreateTransferToken(clientUUID, path, action, ttl, c.GetString("uuid"))
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	auditlog.Log(
		c.ClientIP(),
		c.GetString("uuid"),
		fmt.Sprintf("File %s token created: client=%s, path=%s, ttl=%s", info.Action, auditlog.FormatClientUUID(clientUUID), path, time.Duration(info.ExpiresIn)*time.Second),
		"info",
	)

	api.RespondSuccess(c, gin.H{
		"token":      info.Token,
		"action":     info.Action,
		"expires_in": info.ExpiresIn,
		"expires_at": info.ExpiresAt,
	})
}

func PreviewDownload(c *gin.Context) {
	clientUUID := c.Param("uuid")
	token := strings.TrimSpace(c.Query("preview_token"))
	if clientUUID == "" || token == "" {
		api.RespondError(c, http.StatusBadRequest, "uuid and preview_token are required")
		return
	}

	item, ok := lookupPreviewToken(clientUUID, token)
	if !ok {
		api.RespondError(c, http.StatusUnauthorized, "Invalid or expired preview token")
		return
	}
	if item.Action != "" && item.Action != "download" {
		api.RespondError(c, http.StatusForbidden, "Transfer token is not authorized for download")
		return
	}
	if c.GetString("uuid") == "" && item.Actor != "" {
		c.Set("uuid", item.Actor)
	}
	// The token is bound to the exact path. Keeping the path out of the public
	// URL avoids nested URL encoding issues for non-ASCII filenames.
	// Keep the public URL and response filename ASCII-only. This avoids a
	// compatibility issue in Office Online's fetcher while the token still
	// binds the request to the original (possibly non-ASCII) path.
	filename := strings.TrimSpace(c.Query("filename"))
	if filename == "" {
		filename = "komari-preview"
	}
	downloadFile(c, clientUUID, item.Path, downloadResponseOptions{
		Filename:         filename,
		OfficeCompatible: true,
	})
}

func formatDownloadContentDisposition(disposition, name string, officeCompatible bool) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = filepath.Base(name)
	if name == "." || name == "" || name == "/" {
		name = "download"
	}
	fallback := asciiDownloadFilename(name)
	header := mime.FormatMediaType(disposition, map[string]string{"filename": fallback})
	if officeCompatible || fallback == name {
		return header
	}
	return header + "; filename*=UTF-8''" + url.PathEscape(name)
}

func asciiDownloadFilename(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if isSafeASCIIFilename(name) {
		return name
	}
	extension := filepath.Ext(name)
	if !isSafeASCIIFilename("file" + extension) {
		extension = ""
	}
	return "download" + extension
}

func isSafeASCIIFilename(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	for _, character := range name {
		if character < 0x20 || character > 0x7e || character == '"' || character == '\\' {
			return false
		}
	}
	return true
}

func acquireUploadSession(id, clientUUID, path string, size, offset int64) (*uploadSession, bool, error) {
	if id == "" {
		if offset != 0 {
			return nil, false, errors.New("upload_id is required after the first chunk")
		}
		select {
		case uploadSlots <- struct{}{}:
		default:
			return nil, false, ErrTooManyUploads
		}
		session := &uploadSession{
			ID:        uuid.NewString(),
			UUID:      clientUUID,
			Path:      path,
			Size:      size,
			ChunkSize: DefaultTransferChunkSize,
			ExpiresAt: time.Now().Add(uploadSessionTTL),
			slotHeld:  true,
		}
		uploadMu.Lock()
		uploadSessions[session.ID] = session
		uploadMu.Unlock()
		ensureUploadSessionDirectory()
		saveUploadSession(session)
		return session, true, nil
	}

	if !validUploadSessionID(id) {
		return nil, false, ErrUnknownToken
	}

	uploadMu.Lock()
	session := uploadSessions[id]
	uploadMu.Unlock()
	if session != nil && removeExpiredUploadSession(id, session) {
		session = nil
	}
	if session == nil {
		if restoredSession := restoreUploadSession(id); restoredSession != nil {
			uploadMu.Lock()
			if existing := uploadSessions[id]; existing != nil {
				session = existing
			} else {
				select {
				case uploadSlots <- struct{}{}:
					restoredSession.slotHeld = true
					uploadSessions[id] = restoredSession
					session = restoredSession
				default:
					uploadMu.Unlock()
					return nil, false, ErrTooManyUploads
				}
			}
			uploadMu.Unlock()
		} else {
			return nil, false, ErrUnknownToken
		}
	}
	// Continuation requests identify the session by upload_id and client UUID;
	// path and size are only supplied when creating (or explicitly validating)
	// a session. Treat omitted values as wildcards so chunk/merge can resume.
	if session.UUID != clientUUID ||
		(path != "" && session.Path != path) ||
		(size != 0 && session.Size != size) {
		return nil, false, errors.New("upload session does not match request")
	}
	return session, false, nil
}

func loadUploadSession(id string) (*persistedUploadSession, error) {
	path, err := uploadSessionPath(id)
	if err != nil {
		return nil, ErrUnknownToken
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, ErrUnknownToken
	}
	var restored persistedUploadSession
	if err := json.Unmarshal(data, &restored); err != nil {
		return nil, ErrUnknownToken
	}
	if restored.ID != id {
		return nil, ErrUnknownToken
	}
	if time.Now().After(restored.ExpiresAt) {
		removeUploadSessionState(id)
		return nil, ErrUnknownToken
	}
	return &restored, nil
}

func finishUploadSession(session *uploadSession) {
	if session == nil {
		return
	}
	removeUploadSessionState(session.ID)
	uploadMu.Lock()
	if current := uploadSessions[session.ID]; current == session {
		delete(uploadSessions, session.ID)
		releaseUploadSlotLocked(session)
	}
	uploadMu.Unlock()
}

func uploadSessionExpired(session *uploadSession, now time.Time) bool {
	if session == nil {
		return true
	}
	session.mu.Lock()
	expired := now.After(session.ExpiresAt)
	session.mu.Unlock()
	return expired
}

func removeExpiredUploadSession(id string, session *uploadSession) bool {
	if !uploadSessionExpired(session, time.Now()) {
		return false
	}
	uploadMu.Lock()
	if current := uploadSessions[id]; current != session {
		uploadMu.Unlock()
		return false
	}
	delete(uploadSessions, id)
	releaseUploadSlotLocked(session)
	removeUploadSessionState(id)
	uploadMu.Unlock()
	// The agent owns the temporary part file. Best-effort cleanup is performed
	// after releasing the server lock so a slow/offline agent cannot block the
	// upload session manager.
	go cancelAgentUpload(session)
	return true
}

func releaseUploadSlotLocked(session *uploadSession) {
	if session == nil || !session.slotHeld {
		return
	}
	session.slotHeld = false
	select {
	case <-uploadSlots:
	default:
	}
}

func saveUploadSession(session *uploadSession) {
	data, err := json.Marshal(persistedUploadSession{
		ID:         session.ID,
		UUID:       session.UUID,
		Path:       session.Path,
		Size:       session.Size,
		ChunkSize:  session.ChunkSize,
		NextOffset: session.NextOffset,
		ExpiresAt:  session.ExpiresAt,
	})
	if err != nil {
		return
	}
	path, err := uploadSessionPath(session.ID)
	if err != nil {
		return
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		return
	}
	_ = os.Chtimes(path, session.ExpiresAt, session.ExpiresAt)
}

func removeUploadSessionState(id string) {
	path, err := uploadSessionPath(id)
	if err != nil {
		return
	}
	_ = os.Remove(path)
}

func startUploadCleanup() {
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		for now := range ticker.C {
			uploadMu.Lock()
			sessions := make(map[string]*uploadSession, len(uploadSessions))
			for id, session := range uploadSessions {
				sessions[id] = session
			}
			uploadMu.Unlock()
			for id, session := range sessions {
				if uploadSessionExpired(session, now) {
					removeExpiredUploadSession(id, session)
				}
			}
		}
	}()
}

func ensureUploadSessionDirectory() {
	_ = os.MkdirAll(uploadSessionDir(), 0755)
}

func restoreUploadSession(id string) *uploadSession {
	restored, err := loadUploadSession(id)
	if err != nil {
		return nil
	}
	return &uploadSession{
		ID:         restored.ID,
		UUID:       restored.UUID,
		Path:       restored.Path,
		Size:       restored.Size,
		ChunkSize:  restored.ChunkSize,
		NextOffset: restored.NextOffset,
		ExpiresAt:  restored.ExpiresAt,
	}
}

func cancelAgentUpload(session *uploadSession) {
	if session == nil || session.UUID == "" || session.ID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = Call(ctx, session.UUID, "upload_cancel", map[string]any{
		"upload_id": session.ID,
		"path":      session.Path,
	}, CallOptions{Timeout: 10 * time.Second})
}

func uploadChunkCount(size, chunkSize int64) int64 {
	if size <= 0 || chunkSize <= 0 {
		return 0
	}
	return (size + chunkSize - 1) / chunkSize
}

func parseInt64Query(c *gin.Context, name string) (int64, error) {
	value := c.Query(name)
	if value == "" {
		return 0, fmt.Errorf("%s is required", name)
	}
	return strconv.ParseInt(value, 10, 64)
}

func respondTransferError(c *gin.Context, err error) {
	if err == nil {
		err = errors.New("file transfer failed")
	}
	if err != nil {
		// Keep the public response concise, but retain the complete cause in
		// Gin's request error list so the access log identifies the failing
		// transfer stage instead of showing a bare 502.
		_ = c.Error(err)
	}
	status := http.StatusBadGateway
	switch {
	case isPayloadTooLargeError(err):
		// Preserve a proxy/body-size rejection so the browser can renegotiate
		// the logical chunk instead of retrying the same request forever.
		status = http.StatusRequestEntityTooLarge
	case errors.Is(err, ErrUnsupported):
		status = http.StatusNotImplemented
	case isUnsupportedAgentFileOperation(err):
		// An older Agent (or an Agent with web control disabled) cannot execute
		// the real-time stream operation. This is a protocol/configuration
		// error, not a transient gateway failure; returning 501 prevents the
		// browser from retrying the same chunk forever.
		status = http.StatusNotImplemented
	case errors.Is(err, ErrOffline):
		status = http.StatusServiceUnavailable
	case errors.Is(err, ErrTimeout):
		status = http.StatusGatewayTimeout
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		status = http.StatusRequestTimeout
	case errors.Is(err, ErrUnknownToken):
		status = http.StatusGone
	case errors.Is(err, ErrTooManyUploads):
		status = http.StatusTooManyRequests
	}
	message := err.Error()
	if isUnsupportedAgentFileOperation(err) || errors.Is(err, ErrUnsupported) {
		message = "Agent does not support real-time file transfer; update the Agent binary"
	}
	api.RespondError(c, status, message)
}

func isUnsupportedAgentFileOperation(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "unsupported file operation") ||
		strings.Contains(message, "does not support file operations") ||
		strings.Contains(message, "web control is disabled")
}

func auditFileTransfer(c *gin.Context, action, clientUUID, path string, size int64, extra ...string) {
	actor := c.GetString("uuid")
	parts := []string{
		fmt.Sprintf("File %s: client=%s", action, auditlog.FormatClientUUID(clientUUID)),
		"path=" + path,
		"size=" + auditlog.FormatBytes(size),
	}
	parts = append(parts, extra...)
	auditlog.Log(c.ClientIP(), actor, strings.Join(parts, ", "), "info")
}
