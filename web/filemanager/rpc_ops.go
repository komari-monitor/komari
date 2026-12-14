package filemanager

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	logger "github.com/komari-monitor/komari/utils/log"
	"github.com/komari-monitor/komari/web/api"
)

func generateTransferTokenSecret() (string, error) {
	var raw [24]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

// CreateTransferToken issues a short-lived upload or download token scoped to
// a specific client UUID and remote file path.
func CreateTransferToken(clientUUID, path, action string, ttl time.Duration, actor string) (TransferTokenInfo, error) {
	clientUUID = strings.TrimSpace(clientUUID)
	path = strings.TrimSpace(path)
	if clientUUID == "" || path == "" {
		return TransferTokenInfo{}, errors.New("uuid and path are required")
	}

	normalizedAction := strings.ToLower(strings.TrimSpace(action))
	if normalizedAction == "" {
		normalizedAction = "download"
	}
	if normalizedAction != "download" && normalizedAction != "upload" {
		return TransferTokenInfo{}, errors.New("action must be download or upload")
	}

	if ttl == 0 {
		ttl = previewTokenTTL
	} else if ttl < minTransferTokenTTL || ttl > maxTransferTokenTTL {
		return TransferTokenInfo{}, fmt.Errorf(
			"ttl_seconds must be between %d and %d",
			int(minTransferTokenTTL.Seconds()),
			int(maxTransferTokenTTL.Seconds()),
		)
	}

	token, err := generateTransferTokenSecret()
	if err != nil {
		return TransferTokenInfo{}, fmt.Errorf("failed to generate transfer token: %w", err)
	}

	now := time.Now()
	expiresAt := now.Add(ttl)

	previewTokenMu.Lock()
	for existingToken, entry := range previewTokens {
		if now.After(entry.ExpiresAt) {
			delete(previewTokens, existingToken)
		}
	}
	previewTokens[token] = previewToken{
		ClientUUID: clientUUID,
		Path:       path,
		Action:     normalizedAction,
		Actor:      strings.TrimSpace(actor),
		ExpiresAt:  expiresAt,
	}
	previewTokenMu.Unlock()

	return TransferTokenInfo{
		Token:      token,
		Action:     normalizedAction,
		ClientUUID: clientUUID,
		Path:       path,
		ExpiresIn:  int(ttl / time.Second),
		ExpiresAt:  expiresAt,
	}, nil
}

func lookupPreviewToken(clientUUID, token string) (previewToken, bool) {
	now := time.Now()
	previewTokenMu.Lock()
	defer previewTokenMu.Unlock()

	item, ok := previewTokens[token]
	if !ok {
		return previewToken{}, false
	}
	if now.After(item.ExpiresAt) {
		delete(previewTokens, token)
		return previewToken{}, false
	}
	if item.ClientUUID != clientUUID {
		return previewToken{}, false
	}
	return item, true
}

// PreviewUpload handles tokenized upload requests (both chunked init/chunk/merge/cancel
// and direct PUT / ?operation=direct streaming) for agents and automation tools.
func PreviewUpload(c *gin.Context) {
	cleanupOnce.Do(startUploadCleanup)

	clientUUID := strings.TrimSpace(c.Param("uuid"))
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
	if item.Action != "upload" {
		api.RespondError(c, http.StatusForbidden, "Transfer token is not authorized for upload")
		return
	}
	if c.GetString("uuid") == "" && item.Actor != "" {
		c.Set("uuid", item.Actor)
	}

	operation := strings.ToLower(strings.TrimSpace(c.Query("operation")))
	if c.Request.Method == http.MethodPut || operation == "direct" {
		directUploadFile(c, clientUUID, item.Path)
		return
	}
	if operation == "" {
		operation = "init"
	}

	switch operation {
	case "init":
		var request struct {
			Path      string `json:"path"`
			Size      int64  `json:"size"`
			ChunkSize int64  `json:"chunk_size"`
		}
		parsedJSON := false
		if c.Request.Body != nil && c.Request.ContentLength != 0 {
			err := c.ShouldBindJSON(&request)
			if err == nil {
				parsedJSON = true
			} else if !errors.Is(err, io.EOF) {
				api.RespondError(c, http.StatusBadRequest, fmt.Sprintf("invalid request: %v", err))
				return
			}
		}
		if !parsedJSON {
			if rawSize := strings.TrimSpace(c.Query("size")); rawSize != "" {
				parsed, err := strconv.ParseInt(rawSize, 10, 64)
				if err != nil {
					api.RespondError(c, http.StatusBadRequest, "size must be an integer")
					return
				}
				request.Size = parsed
			}
			if rawChunk := strings.TrimSpace(c.Query("chunk_size")); rawChunk != "" {
				parsed, err := strconv.ParseInt(rawChunk, 10, 64)
				if err != nil {
					api.RespondError(c, http.StatusBadRequest, "chunk_size must be an integer")
					return
				}
				request.ChunkSize = parsed
			}
		}
		if requestedPath := strings.TrimSpace(request.Path); requestedPath != "" && requestedPath != item.Path {
			api.RespondError(c, http.StatusForbidden, "Transfer token path does not match request path")
			return
		}
		initRemoteUploadForPath(c, clientUUID, item.Path, request.Size, request.ChunkSize)
	case "chunk":
		uploadRemoteChunkForPath(c, clientUUID, item.Path)
	case "merge":
		mergeRemoteUploadForPath(c, clientUUID, item.Path)
	case "cancel":
		cancelUploadForPath(c, clientUUID, item.Path)
	default:
		api.RespondError(c, http.StatusNotFound, "unknown upload operation")
	}
}

func directUploadChunkSize(c *gin.Context, totalSize int64) int64 {
	chunkSize := DefaultTransferChunkSize
	if requested := strings.TrimSpace(c.Query("chunk_size")); requested != "" {
		if value, err := strconv.ParseInt(requested, 10, 64); err == nil && value >= MinTransferChunkSize && value <= MaxTransferChunkSize {
			chunkSize = value
		}
	}
	if totalSize > 0 && totalSize < chunkSize {
		return totalSize
	}
	return chunkSize
}

func directUploadFile(c *gin.Context, clientUUID, targetPath string) {
	select {
	case uploadSlots <- struct{}{}:
	default:
		respondTransferError(c, ErrTooManyUploads)
		return
	}
	defer func() { <-uploadSlots }()

	totalSize := c.Request.ContentLength
	if totalSize > MaxUploadSize {
		api.RespondError(c, http.StatusRequestEntityTooLarge, fmt.Sprintf("upload exceeds maximum size of %d bytes", MaxUploadSize))
		return
	}

	if totalSize >= 0 {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, totalSize+1)
		if err := directUploadKnownStream(c.Request.Context(), clientUUID, targetPath, c.Request.Body, totalSize, directUploadChunkSize(c, totalSize)); err != nil {
			respondTransferError(c, err)
			return
		}
		auditFileTransfer(c, "upload", clientUUID, targetPath, totalSize, "mode=direct")
		api.RespondSuccess(c, gin.H{"complete": true, "path": targetPath, "size": totalSize})
		return
	}

	// Unknown Content-Length (e.g. HTTP chunked transfer): read up to DefaultTransferChunkSize
	// in memory first, and spill to a temporary file only if larger.
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, MaxUploadSize+1)
	buf := make([]byte, 0, min(64*1024, DefaultTransferChunkSize))
	chunkBuf := make([]byte, 32*1024)
	var tmpFile *os.File
	defer func() {
		if tmpFile != nil {
			name := tmpFile.Name()
			_ = tmpFile.Close()
			_ = os.Remove(name)
		}
	}()

	var observedSize int64
	for {
		n, readErr := c.Request.Body.Read(chunkBuf)
		if n > 0 {
			observedSize += int64(n)
			if observedSize > MaxUploadSize {
				api.RespondError(c, http.StatusRequestEntityTooLarge, fmt.Sprintf("upload exceeds maximum size of %d bytes", MaxUploadSize))
				return
			}
			if tmpFile == nil && observedSize <= DefaultTransferChunkSize {
				buf = append(buf, chunkBuf[:n]...)
			} else {
				if tmpFile == nil {
					var err error
					tmpFile, err = os.CreateTemp("", "komari-direct-upload-*")
					if err != nil {
						respondTransferError(c, err)
						return
					}
					if len(buf) > 0 {
						if _, err := tmpFile.Write(buf); err != nil {
							respondTransferError(c, err)
							return
						}
						buf = nil
					}
				}
				if _, err := tmpFile.Write(chunkBuf[:n]); err != nil {
					respondTransferError(c, err)
					return
				}
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			respondTransferError(c, readErr)
			return
		}
	}

	var src io.Reader
	if tmpFile != nil {
		if _, err := tmpFile.Seek(0, io.SeekStart); err != nil {
			respondTransferError(c, err)
			return
		}
		src = tmpFile
	} else {
		src = bytes.NewReader(buf)
	}

	if err := directUploadKnownStream(c.Request.Context(), clientUUID, targetPath, src, observedSize, directUploadChunkSize(c, observedSize)); err != nil {
		respondTransferError(c, err)
		return
	}
	auditFileTransfer(c, "upload", clientUUID, targetPath, observedSize, "mode=direct")
	api.RespondSuccess(c, gin.H{"complete": true, "path": targetPath, "size": observedSize})
}

func directUploadKnownStream(ctx context.Context, clientUUID, targetPath string, src io.Reader, totalSize, chunkSize int64) error {
	if totalSize < 0 || totalSize > MaxUploadSize {
		return fmt.Errorf("size must be between 0 and %d bytes", MaxUploadSize)
	}
	if totalSize == 0 {
		_, err := Call(ctx, clientUUID, "create", map[string]any{
			"path": targetPath,
		}, CallOptions{Timeout: 60 * time.Second})
		return err
	}
	if chunkSize <= 0 || chunkSize > MaxTransferChunkSize {
		chunkSize = DefaultTransferChunkSize
	}
	if totalSize < chunkSize {
		chunkSize = totalSize
	}

	chunkCount := uploadChunkCount(totalSize, chunkSize)
	uploadID := uuid.NewString()
	cleanupOnError := true
	defer func() {
		if !cleanupOnError {
			return
		}
		cancelCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = Call(cancelCtx, clientUUID, "upload_cancel", map[string]any{
			"upload_id": uploadID,
			"path":      targetPath,
		}, CallOptions{Timeout: 10 * time.Second})
	}()

	for index := int64(0); index < chunkCount; index++ {
		offset := index * chunkSize
		expectedSize := min(chunkSize, totalSize-offset)
		isFinalChunk := index == chunkCount-1

		if err := sendUploadChunkStream(ctx, clientUUID, targetPath, uploadID, src, offset, expectedSize, index, chunkCount, totalSize, chunkSize, isFinalChunk); err != nil {
			return err
		}
	}

	_, err := Call(ctx, clientUUID, "upload_commit", map[string]any{
		"path":        targetPath,
		"upload_id":   uploadID,
		"chunk_index": chunkCount,
		"chunk_count": chunkCount,
		"total_size":  totalSize,
		"chunk_size":  chunkSize,
		"offset":      totalSize,
		"first":       false,
		"final":       true,
	}, CallOptions{Timeout: 90 * time.Second})
	if err != nil {
		return err
	}
	cleanupOnError = false
	return nil
}

func sendUploadChunkStream(
	parentCtx context.Context,
	clientUUID, targetPath, uploadID string,
	src io.Reader,
	offset, expectedSize, chunkIndex, chunkCount, totalSize, chunkSize int64,
	probeEOF bool,
) error {
	transfer, err := newStreamTransfer(parentCtx, clientUUID, streamUploadDirection, expectedSize)
	if err != nil {
		return err
	}
	defer transfer.close(nil)

	args := map[string]any{
		"path":           targetPath,
		"offset":         offset,
		"chunk_index":    chunkIndex,
		"chunk_count":    chunkCount,
		"total_size":     totalSize,
		"chunk_size":     chunkSize,
		"upload_id":      uploadID,
		"first":          chunkIndex == 0,
		"final":          false,
		"transfer_id":    transfer.id,
		"transfer_token": transfer.token,
	}

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	callDone := make(chan error, 1)
	go func() {
		_, callErr := Call(ctx, clientUUID, "upload_stream", args, CallOptions{Timeout: streamCallTimeout})
		callDone <- callErr
	}()

	bodyDone := make(chan streamCopyResult, 1)
	go func() {
		var written int64
		var copyErr error
		if probeEOF {
			written, copyErr = copyExactStream(transfer.writer, src, expectedSize, false, nil)
		} else {
			written, copyErr = copyStream(transfer.writer, src, expectedSize, false, nil)
		}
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
	contextDone := parentCtx.Done()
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
				if closer, ok := src.(io.Closer); ok {
					_ = closer.Close()
				}
				transfer.close(callErr)
			}
		case <-contextDone:
			cancel()
			if closer, ok := src.(io.Closer); ok {
				_ = closer.Close()
			}
			transfer.close(parentCtx.Err())
			contextDone = nil
		}
	}

	if callErr != nil {
		return callErr
	}
	return bodyResult.err
}

// ReadFileBytes reads a bounded slice of a remote file over the existing
// download_stream agent relay. Negative offset reads relative to EOF.
func ReadFileBytes(ctx context.Context, clientUUID, path string, offset, limit int64) ([]byte, int64, int64, bool, error) {
	clientUUID = strings.TrimSpace(clientUUID)
	path = strings.TrimSpace(path)
	if clientUUID == "" || path == "" {
		return nil, 0, 0, false, errors.New("uuid and path are required")
	}

	if limit <= 0 {
		limit = DefaultRPCFileReadBytes
	}
	if limit > MaxRPCFileReadBytes {
		limit = MaxRPCFileReadBytes
	}

	raw, err := Call(ctx, clientUUID, "stat", map[string]any{"path": path}, CallOptions{Timeout: 30 * time.Second})
	if err != nil {
		return nil, 0, 0, false, err
	}
	var info struct {
		Size       int64     `json:"size"`
		IsDir      bool      `json:"is_dir"`
		ModifiedAt time.Time `json:"modified_at"`
	}
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, 0, 0, false, fmt.Errorf("invalid file metadata from agent: %w", err)
	}
	if info.IsDir {
		return nil, 0, 0, false, errors.New("cannot read a directory")
	}
	if info.Size < 0 {
		return nil, 0, 0, false, errors.New("invalid negative file size from agent")
	}

	totalSize := info.Size
	resolvedOffset := offset
	if resolvedOffset < 0 {
		resolvedOffset = max(0, totalSize+offset)
	}
	if resolvedOffset >= totalSize {
		return []byte{}, totalSize, totalSize, true, nil
	}

	readLen := min(limit, totalSize-resolvedOffset)
	if readLen <= 0 {
		return []byte{}, resolvedOffset, totalSize, true, nil
	}

	transfer, err := newStreamTransfer(ctx, clientUUID, streamDownloadDirection, readLen)
	if err != nil {
		return nil, 0, 0, false, err
	}
	defer transfer.close(nil)

	args := map[string]any{
		"transfer_id":    transfer.id,
		"transfer_token": transfer.token,
		"path":           path,
		"offset":         resolvedOffset,
		"length":         readLen,
		"chunk_index":    int64(0),
		"file_size":      totalSize,
	}
	if !info.ModifiedAt.IsZero() {
		args["modified_at"] = info.ModifiedAt.UTC().Format(time.RFC3339Nano)
	}

	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	callDone := make(chan error, 1)
	go func() {
		_, callErr := Call(callCtx, clientUUID, "download_stream", args, CallOptions{Timeout: 60 * time.Second})
		callDone <- callErr
	}()

	var buf bytes.Buffer
	buf.Grow(int(readLen))
	copyDone := make(chan streamCopyResult, 1)
	go func() {
		written, copyErr := copyExactStream(&buf, transfer.reader, readLen, false, nil)
		if copyErr == nil && written != readLen {
			copyErr = fmt.Errorf("download stream ended after %d of %d bytes", written, readLen)
		}
		copyDone <- streamCopyResult{bytes: written, err: copyErr}
	}()

	var copyResult streamCopyResult
	var callErr error
	copyFinished, callFinished := false, false
	contextDone := ctx.Done()
	for !copyFinished || !callFinished {
		select {
		case copyResult = <-copyDone:
			copyFinished = true
			if copyResult.err != nil {
				cancel()
				transfer.close(copyResult.err)
			}
		case callErr = <-callDone:
			callFinished = true
			if callErr != nil {
				cancel()
				transfer.close(callErr)
			}
		case <-contextDone:
			cancel()
			transfer.close(ctx.Err())
			contextDone = nil
		}
	}

	data := buf.Bytes()
	if copyResult.err == nil && int64(len(data)) == readLen {
		eof := resolvedOffset+int64(len(data)) >= totalSize
		return data, resolvedOffset, totalSize, eof, nil
	}
	if copyResult.err != nil {
		if callErr != nil && isRelayPipeError(copyResult.err) {
			return nil, 0, 0, false, callErr
		}
		return nil, 0, 0, false, copyResult.err
	}
	if callErr != nil {
		return nil, 0, 0, false, callErr
	}
	logger.Warnf("file-transfer", "rpc file read short read client=%s path=%q got=%d want=%d", clientUUID, path, len(data), readLen)
	return nil, 0, 0, false, fmt.Errorf("download stream returned %d of %d bytes", len(data), readLen)
}

// WriteFileBytes overwrites or creates a small remote file via the existing
// upload_stream / upload_commit agent relay.
func WriteFileBytes(ctx context.Context, clientUUID, path string, data []byte) error {
	clientUUID = strings.TrimSpace(clientUUID)
	path = strings.TrimSpace(path)
	if clientUUID == "" || path == "" {
		return errors.New("uuid and path are required")
	}
	if int64(len(data)) > MaxRPCFileWriteBytes {
		return fmt.Errorf("content exceeds maximum RPC write size of %d bytes", MaxRPCFileWriteBytes)
	}

	select {
	case uploadSlots <- struct{}{}:
	default:
		return ErrTooManyUploads
	}
	defer func() { <-uploadSlots }()

	return directUploadKnownStream(ctx, clientUUID, path, bytes.NewReader(data), int64(len(data)), MaxTransferChunkSize)
}
