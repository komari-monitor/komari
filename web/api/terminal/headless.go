package terminal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/database/clients"
	"github.com/komari-monitor/komari/utils"
)

const (
	defaultHeadlessCols      = 120
	defaultHeadlessRows      = 36
	maxHeadlessBufferBytes   = 2 * 1024 * 1024
	defaultHeadlessReadBytes = 65536
	maxHeadlessReadBytes     = 524288
	defaultHeadlessWaitReady = 10 * time.Second
	maxHeadlessWaitReady     = 30 * time.Second
	maxHeadlessReadWaitMS    = 30000
	defaultHeadlessIdleMS    = 250
)

var (
	ansiCSIPattern = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	ansiOSCPattern = regexp.MustCompile(`(?s)\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	ansiDCSPattern = regexp.MustCompile(`(?s)\x1b[PX^_].*?(?:\x07|\x1b\\)`)
	ansiCharSetPat = regexp.MustCompile(`\x1b[()*+][A-Za-z0-9]`)
	ansiTwoBytePat = regexp.MustCompile(`\x1b[@-Z\\-_]`)
)

// HeadlessEndpoint manages asynchronous PTY I/O and ring-buffer state for an
// AI agent / RPC caller without needing a browser WebSocket.
type HeadlessEndpoint struct {
	requestID  string
	clientUUID string
	userUUID   string
	isAPIKey   bool

	mu           sync.Mutex
	keepalive    time.Duration
	expiresAt    time.Time
	cols         int
	rows         int
	buf          []byte
	baseOffset   int64
	totalBytes   int64
	readCursor   int64
	lastOutputAt time.Time
	meta         json.RawMessage
	ready        bool
	readyOnce    sync.Once
	readyCh      chan struct{}
	closed       bool
	closedCh     chan struct{}
	outputNotify chan struct{}
	idleTimer    *time.Timer
	idleGen      uint64
}

// HeadlessSessionSnapshot describes one active headless terminal session.
type HeadlessSessionSnapshot struct {
	RequestID        string          `json:"request_id"`
	UUID             string          `json:"uuid"`
	AgentConnected   bool            `json:"agent_connected"`
	CreatedAt        time.Time       `json:"created_at"`
	KeepaliveSeconds int             `json:"keepalive_seconds"`
	ExpiresAt        time.Time       `json:"expires_at"`
	Cursor           int64           `json:"cursor"`
	ReadCursor       int64           `json:"read_cursor"`
	BufferedBytes    int             `json:"buffered_bytes"`
	Cols             int             `json:"cols"`
	Rows             int             `json:"rows"`
	ShellIntegration bool            `json:"shell_integration"`
	Meta             json.RawMessage `json:"meta,omitempty"`
}

// OpenHeadlessOptions configures a new headless terminal session.
type OpenHeadlessOptions struct {
	ClientUUID       string
	UserUUID         string
	IsAPIKey         bool
	RequesterIP      string
	KeepaliveSeconds int
	Cols             int
	Rows             int
	ShellIntegration bool
	WaitReadySeconds *int
}

// InputHeadlessOptions describes writes/resizes to a headless session.
type InputHeadlessOptions struct {
	RequestID        string
	UserUUID         string
	IsAPIKey         bool
	Input            string
	AppendNewline    bool
	Ctrl             string
	Cols             int
	Rows             int
	WaitMS           *int
	IdleMS           *int
	StripANSI        *bool
	KeepaliveSeconds *int
}

// ReadHeadlessOptions configures incremental cursor reads from a headless session.
type ReadHeadlessOptions struct {
	RequestID        string
	UserUUID         string
	IsAPIKey         bool
	Cursor           *int64
	MaxBytes         int
	WaitMS           int
	IdleMS           *int
	StripANSI        *bool
	KeepaliveSeconds *int
}

// HeadlessReadResult carries incremental PTY output and session state.
type HeadlessReadResult struct {
	RequestID        string          `json:"request_id"`
	UUID             string          `json:"uuid"`
	AgentConnected   bool            `json:"agent_connected"`
	Closed           bool            `json:"closed"`
	BytesSent        int             `json:"bytes_sent,omitempty"`
	Cursor           int64           `json:"cursor"`
	TotalBytes       int64           `json:"total_bytes"`
	DroppedBytes     int64           `json:"dropped_bytes"`
	BytesRead        int             `json:"bytes_read"`
	Output           string          `json:"output"`
	KeepaliveSeconds int             `json:"keepalive_seconds"`
	ExpiresAt        time.Time       `json:"expires_at"`
	Meta             json.RawMessage `json:"meta,omitempty"`
}

func newHeadlessEndpoint(requestID, clientUUID, userUUID string, isAPIKey bool, keepalive time.Duration, cols, rows int) *HeadlessEndpoint {
	h := &HeadlessEndpoint{
		requestID:    requestID,
		clientUUID:   clientUUID,
		userUUID:     userUUID,
		isAPIKey:     isAPIKey,
		keepalive:    keepalive,
		expiresAt:    time.Now().Add(keepalive),
		cols:         cols,
		rows:         rows,
		readyCh:      make(chan struct{}),
		closedCh:     make(chan struct{}),
		outputNotify: make(chan struct{}, 1),
	}
	h.mu.Lock()
	h.resetIdleTimerLocked()
	h.mu.Unlock()
	return h
}

func (h *HeadlessEndpoint) resetIdleTimerLocked() {
	if h.closed || h.keepalive <= 0 {
		return
	}
	h.idleGen++
	gen := h.idleGen
	h.expiresAt = time.Now().Add(h.keepalive)
	if h.idleTimer != nil {
		h.idleTimer.Stop()
	}
	reqID := h.requestID
	h.idleTimer = time.AfterFunc(h.keepalive, func() {
		expireHeadlessSession(reqID, h, gen)
	})
}

func expireHeadlessSession(requestID string, h *HeadlessEndpoint, expectedGen uint64) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed || h.idleGen != expectedGen {
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()

	TerminalSessionsMutex.Lock()
	session := TerminalSessions[requestID]
	if session == nil || session.Headless != h {
		TerminalSessionsMutex.Unlock()
		return
	}
	if session.auditEndReason == "" {
		session.auditEndReason = "expired"
	}
	TerminalSessionsMutex.Unlock()

	closeSession(requestID)
}

// Touch extends the idle keepalive deadline and optionally updates the session keepalive duration.
func (h *HeadlessEndpoint) Touch(newKeepalive time.Duration) {
	if h == nil {
		return
	}
	h.mu.Lock()
	if !h.closed {
		if clamped := clampTerminalRetention(newKeepalive); clamped > 0 {
			h.keepalive = clamped
		}
		h.resetIdleTimerLocked()
	}
	h.mu.Unlock()
}

// Dimensions returns the configured PTY dimensions.
func (h *HeadlessEndpoint) Dimensions() (int, int) {
	if h == nil {
		return 0, 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.cols, h.rows
}

// Cursor returns the current monotonic output offset.
func (h *HeadlessEndpoint) Cursor() int64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.totalBytes
}

func (h *HeadlessEndpoint) markAgentReady() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.ready = true
	h.mu.Unlock()
	h.readyOnce.Do(func() {
		close(h.readyCh)
	})
	h.signalOutput()
}

func (h *HeadlessEndpoint) markAgentDisconnected() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.ready = false
	h.mu.Unlock()
	h.signalOutput()
}

// Close marks the headless endpoint closed and cancels its idle timer.
func (h *HeadlessEndpoint) Close() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	if h.idleTimer != nil {
		h.idleTimer.Stop()
		h.idleTimer = nil
	}
	close(h.closedCh)
	h.mu.Unlock()
	h.signalOutput()
}

func (h *HeadlessEndpoint) signalOutput() {
	select {
	case h.outputNotify <- struct{}{}:
	default:
	}
}

// AppendOutput appends raw PTY output bytes into the bounded ring buffer.
func (h *HeadlessEndpoint) AppendOutput(data []byte) {
	if h == nil || len(data) == 0 {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	if len(data) >= maxHeadlessBufferBytes {
		tail := data[len(data)-maxHeadlessBufferBytes:]
		h.totalBytes += int64(len(data))
		h.baseOffset = h.totalBytes - int64(len(tail))
		h.buf = append(h.buf[:0], tail...)
	} else {
		h.buf = append(h.buf, data...)
		h.totalBytes += int64(len(data))
		if len(h.buf) > maxHeadlessBufferBytes {
			overflow := len(h.buf) - maxHeadlessBufferBytes
			copy(h.buf, h.buf[overflow:])
			h.buf = h.buf[:maxHeadlessBufferBytes]
			h.baseOffset += int64(overflow)
		}
	}
	h.lastOutputAt = time.Now()
	h.mu.Unlock()
	h.signalOutput()
}

// SetMeta records the latest agent metadata payload from a controlTypeMeta frame.
func (h *HeadlessEndpoint) SetMeta(frameBytes []byte) {
	if h == nil || len(frameBytes) == 0 {
		return
	}
	var parsed struct {
		Meta json.RawMessage `json:"meta"`
	}
	if err := json.Unmarshal(frameBytes, &parsed); err != nil || len(parsed.Meta) == 0 {
		return
	}
	copied := make([]byte, len(parsed.Meta))
	copy(copied, parsed.Meta)

	h.mu.Lock()
	if !h.closed {
		h.meta = copied
	}
	h.mu.Unlock()
}

func (h *HeadlessEndpoint) snapshotLocked(agentConnected bool, createdAt time.Time, shellIntegration bool) HeadlessSessionSnapshot {
	var metaCopy json.RawMessage
	if len(h.meta) > 0 {
		metaCopy = append(json.RawMessage(nil), h.meta...)
	}
	return HeadlessSessionSnapshot{
		RequestID:        h.requestID,
		UUID:             h.clientUUID,
		AgentConnected:   agentConnected,
		CreatedAt:        createdAt,
		KeepaliveSeconds: int(h.keepalive / time.Second),
		ExpiresAt:        h.expiresAt,
		Cursor:           h.totalBytes,
		ReadCursor:       h.readCursor,
		BufferedBytes:    len(h.buf),
		Cols:             h.cols,
		Rows:             h.rows,
		ShellIntegration: shellIntegration,
		Meta:             metaCopy,
	}
}

func (h *HeadlessEndpoint) waitAndRead(
	ctx context.Context,
	cursorOpt *int64,
	waitAfterOpt *int64,
	maxBytes int,
	wait time.Duration,
	idleSettle time.Duration,
	stripANSI bool,
	updateReadCursor bool,
) (HeadlessReadResult, error) {
	if maxBytes <= 0 {
		maxBytes = defaultHeadlessReadBytes
	}
	if maxBytes > maxHeadlessReadBytes {
		maxBytes = maxHeadlessReadBytes
	}

	h.mu.Lock()
	var startCursor int64
	if cursorOpt != nil {
		startCursor = max(0, *cursorOpt)
	} else {
		startCursor = h.readCursor
	}
	waitThreshold := startCursor
	if waitAfterOpt != nil {
		waitThreshold = max(0, *waitAfterOpt)
	}
	alreadyAvailable := h.totalBytes > waitThreshold
	closedNow := h.closed
	h.mu.Unlock()

	if wait > 0 && !closedNow {
		deadlineTimer := time.NewTimer(wait)
		defer deadlineTimer.Stop()

		var settleTimer *time.Timer
		var settleCh <-chan time.Time
		if alreadyAvailable && idleSettle > 0 {
			settleTimer = time.NewTimer(idleSettle)
			settleCh = settleTimer.C
		} else if alreadyAvailable && idleSettle <= 0 {
			wait = 0
		}
		defer func() {
			if settleTimer != nil {
				settleTimer.Stop()
			}
		}()

		for wait > 0 {
			select {
			case <-ctx.Done():
				return HeadlessReadResult{}, ctx.Err()
			case <-h.closedCh:
				goto collect
			case <-deadlineTimer.C:
				goto collect
			case <-settleCh:
				goto collect
			case <-h.outputNotify:
				h.mu.Lock()
				hasNew := h.totalBytes > waitThreshold
				isClosed := h.closed
				h.mu.Unlock()
				if isClosed {
					goto collect
				}
				if hasNew {
					if idleSettle <= 0 {
						goto collect
					}
					if settleTimer == nil {
						settleTimer = time.NewTimer(idleSettle)
						settleCh = settleTimer.C
					} else {
						if !settleTimer.Stop() {
							select {
							case <-settleTimer.C:
							default:
							}
						}
						settleTimer.Reset(idleSettle)
					}
				}
			}
		}
	}

collect:
	agentConnected := hasAttachedAgent(h.requestID)

	h.mu.Lock()
	defer h.mu.Unlock()

	effectiveStart := startCursor
	var dropped int64
	if effectiveStart < h.baseOffset {
		dropped = h.baseOffset - effectiveStart
		effectiveStart = h.baseOffset
	}
	if effectiveStart > h.totalBytes {
		effectiveStart = h.totalBytes
	}

	available := int(h.totalBytes - effectiveStart)
	toRead := min(available, maxBytes)
	rawOffset := int(effectiveStart - h.baseOffset)
	chunk := make([]byte, toRead)
	if toRead > 0 {
		copy(chunk, h.buf[rawOffset:rawOffset+toRead])
	}
	nextCursor := effectiveStart + int64(toRead)
	if updateReadCursor && nextCursor > h.readCursor {
		h.readCursor = nextCursor
	}

	var metaCopy json.RawMessage
	if len(h.meta) > 0 {
		metaCopy = append(json.RawMessage(nil), h.meta...)
	}

	text := string(chunk)
	if stripANSI {
		text = stripANSISequences(text)
	} else {
		text = strings.ToValidUTF8(text, "\ufffd")
	}

	return HeadlessReadResult{
		RequestID:        h.requestID,
		UUID:             h.clientUUID,
		AgentConnected:   agentConnected,
		Closed:           h.closed,
		Cursor:           nextCursor,
		TotalBytes:       h.totalBytes,
		DroppedBytes:     dropped,
		BytesRead:        len(chunk),
		Output:           text,
		KeepaliveSeconds: int(h.keepalive / time.Second),
		ExpiresAt:        h.expiresAt,
		Meta:             metaCopy,
	}, nil
}

// OpenHeadless opens a server-side headless PTY session against an online agent.
func OpenHeadless(ctx context.Context, opts OpenHeadlessOptions) (HeadlessSessionSnapshot, error) {
	clientUUID := strings.TrimSpace(opts.ClientUUID)
	if clientUUID == "" {
		return HeadlessSessionSnapshot{}, errors.New("uuid is required")
	}
	if _, err := clients.GetClientByUUID(clientUUID); err != nil {
		return HeadlessSessionSnapshot{}, fmt.Errorf("client not found: %w", err)
	}

	keepalive := terminalSessionRetention
	if opts.KeepaliveSeconds < 0 {
		return HeadlessSessionSnapshot{}, errors.New("keepalive_seconds must be positive")
	}
	if opts.KeepaliveSeconds > 0 {
		keepalive = clampTerminalRetention(time.Duration(opts.KeepaliveSeconds) * time.Second)
	}

	cols := opts.Cols
	if cols <= 0 {
		cols = defaultHeadlessCols
	} else if cols < 10 {
		cols = 10
	} else if cols > 500 {
		cols = 500
	}

	rows := opts.Rows
	if rows <= 0 {
		rows = defaultHeadlessRows
	} else if rows < 5 {
		rows = 5
	} else if rows > 200 {
		rows = 200
	}

	waitReady := defaultHeadlessWaitReady
	if opts.WaitReadySeconds != nil {
		if *opts.WaitReadySeconds <= 0 {
			waitReady = 0
		} else {
			waitReady = min(time.Duration(*opts.WaitReadySeconds)*time.Second, maxHeadlessWaitReady)
		}
	}

	requesterIP := strings.TrimSpace(opts.RequesterIP)
	if requesterIP == "" {
		requesterIP = "127.0.0.1"
	}

	id := utils.GenerateRandomString(32)
	shellIntegration := opts.ShellIntegration
	now := time.Now()
	headless := newHeadlessEndpoint(id, clientUUID, opts.UserUUID, opts.IsAPIKey, keepalive, cols, rows)

	clientLabel := auditlog.FormatClientUUID(clientUUID)
	auditMsg := formatTerminalAuditMessage(terminalAuditSnapshot{
		clientLabel: clientLabel,
		terminalID:  id,
		status:      "active",
		connects:    1,
		startedAt:   now.UTC(),
	})
	auditID := auditlog.LogWithID(requesterIP, opts.UserUUID, auditMsg, "terminal")

	session := &TerminalSession{
		UUID:             clientUUID,
		UserUUID:         opts.UserUUID,
		RequesterIp:      requesterIP,
		CreatedAt:        now,
		ShellIntegration: &shellIntegration,
		Retention:        keepalive,
		Headless:         headless,
		auditLogID:       auditID,
		auditClient:      clientLabel,
		auditConnects:    1,
		auditStartedAt:   now.UTC(),
	}

	TerminalSessionsMutex.Lock()
	pruneTerminatedSessionsLocked(now)
	delete(terminatedSessions, id)
	TerminalSessions[id] = session
	TerminalSessionsMutex.Unlock()

	if !dispatchTerminalRequest(clientUUID, id, shellIntegration, session.retentionSeconds(), "") {
		closeSession(id)
		return HeadlessSessionSnapshot{}, errors.New("client offline or terminal dispatch rejected")
	}

	if waitReady > 0 {
		timer := time.NewTimer(waitReady)
		select {
		case <-headless.readyCh:
			timer.Stop()
		case <-headless.closedCh:
			timer.Stop()
			return HeadlessSessionSnapshot{}, errors.New("headless terminal closed before agent became ready")
		case <-ctx.Done():
			timer.Stop()
			closeSession(id)
			return HeadlessSessionSnapshot{}, ctx.Err()
		case <-timer.C:
		}
	}

	TerminalSessionsMutex.Lock()
	current := TerminalSessions[id]
	if current == nil || current.Headless != headless {
		TerminalSessionsMutex.Unlock()
		return HeadlessSessionSnapshot{}, errors.New("headless terminal session closed")
	}
	agentConnected := current.Agent != nil
	createdAt := current.CreatedAt
	shellInt := current.shellIntegrationEnabled()
	headless.mu.Lock()
	snap := headless.snapshotLocked(agentConnected, createdAt, shellInt)
	headless.mu.Unlock()
	TerminalSessionsMutex.Unlock()

	return snap, nil
}

func authorizeHeadless(requestID, userUUID string, isAPIKey bool) (*TerminalSession, *HeadlessEndpoint, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil, nil, errors.New("request_id is required")
	}
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()
	session := TerminalSessions[requestID]
	if session == nil || session.Headless == nil {
		return nil, nil, errors.New("headless terminal session not found")
	}
	if !isAPIKey && (userUUID == "" || session.UserUUID != userUUID) {
		return nil, nil, errors.New("permission denied for terminal session")
	}
	return session, session.Headless, nil
}

// InputHeadless sends keystrokes/control keys/resize events to a headless session
// and optionally waits briefly for command output.
func InputHeadless(ctx context.Context, opts InputHeadlessOptions) (HeadlessReadResult, error) {
	requestID := strings.TrimSpace(opts.RequestID)
	session, headless, err := authorizeHeadless(requestID, opts.UserUUID, opts.IsAPIKey)
	if err != nil {
		return HeadlessReadResult{}, err
	}

	var keepaliveDur time.Duration
	if opts.KeepaliveSeconds != nil {
		if *opts.KeepaliveSeconds <= 0 {
			return HeadlessReadResult{}, errors.New("keepalive_seconds must be positive")
		}
		keepaliveDur = clampTerminalRetention(time.Duration(*opts.KeepaliveSeconds) * time.Second)
	}

	var payload []byte
	if strings.TrimSpace(opts.Ctrl) != "" {
		ctrlBytes, ctrlErr := resolveCtrlSequence(opts.Ctrl)
		if ctrlErr != nil {
			return HeadlessReadResult{}, ctrlErr
		}
		payload = append(payload, ctrlBytes...)
	}
	if opts.Input != "" {
		payload = append(payload, []byte(opts.Input)...)
	}
	if opts.AppendNewline && (len(payload) == 0 || (payload[len(payload)-1] != '\n' && payload[len(payload)-1] != '\r')) {
		// Carriage return ('\r') acts as Enter on both Unix PTYs (ICRNL) and Windows ConPTY (PowerShell/cmd).
		payload = append(payload, '\r')
	}

	hasResize := opts.Cols > 0 && opts.Rows > 0
	if len(payload) == 0 && !hasResize && keepaliveDur <= 0 {
		return HeadlessReadResult{}, errors.New("input, ctrl, resize (cols/rows), or keepalive_seconds is required")
	}

	headless.Touch(keepaliveDur)
	TerminalSessionsMutex.Lock()
	current := TerminalSessions[requestID]
	if current != session || current.Headless != headless {
		TerminalSessionsMutex.Unlock()
		return HeadlessReadResult{}, errors.New("headless terminal session closed")
	}
	if keepaliveDur > 0 {
		current.Retention = keepaliveDur
	}
	agent := current.Agent
	TerminalSessionsMutex.Unlock()

	if agent == nil && (len(payload) > 0 || hasResize) {
		return HeadlessReadResult{}, errors.New("agent is not currently connected to terminal session")
	}

	beforeCursor := headless.Cursor()
	if hasResize {
		cols := min(max(opts.Cols, 10), 500)
		rows := min(max(opts.Rows, 5), 200)
		headless.mu.Lock()
		headless.cols = cols
		headless.rows = rows
		headless.mu.Unlock()
		if writeErr := agent.WriteJSON(struct {
			Type string `json:"type"`
			Cols int    `json:"cols"`
			Rows int    `json:"rows"`
		}{Type: controlTypeResize, Cols: cols, Rows: rows}); writeErr != nil {
			suspendAgent(requestID, agent)
			return HeadlessReadResult{}, fmt.Errorf("failed to send terminal resize: %w", writeErr)
		}
	}

	if len(payload) > 0 {
		if writeErr := agent.WriteMessage(websocket.BinaryMessage, payload); writeErr != nil {
			suspendAgent(requestID, agent)
			return HeadlessReadResult{}, fmt.Errorf("failed to send terminal input: %w", writeErr)
		}
	}

	waitMS := 0
	if opts.WaitMS != nil {
		waitMS = *opts.WaitMS
	} else if len(payload) > 0 {
		waitMS = 1000
	}
	if waitMS < 0 {
		waitMS = 0
	}
	if waitMS > maxHeadlessReadWaitMS {
		waitMS = maxHeadlessReadWaitMS
	}

	idleMS := defaultHeadlessIdleMS
	if opts.IdleMS != nil {
		idleMS = max(0, *opts.IdleMS)
	}
	stripANSI := true
	if opts.StripANSI != nil {
		stripANSI = *opts.StripANSI
	}

	res, err := headless.waitAndRead(
		ctx,
		nil,
		&beforeCursor,
		defaultHeadlessReadBytes,
		time.Duration(waitMS)*time.Millisecond,
		time.Duration(idleMS)*time.Millisecond,
		stripANSI,
		true,
	)
	if err != nil {
		return HeadlessReadResult{}, err
	}
	res.BytesSent = len(payload)
	return res, nil
}

// ReadHeadless reads buffered output from a headless session starting at cursor
// (or the stored read cursor when omitted).
func ReadHeadless(ctx context.Context, opts ReadHeadlessOptions) (HeadlessReadResult, error) {
	requestID := strings.TrimSpace(opts.RequestID)
	session, headless, err := authorizeHeadless(requestID, opts.UserUUID, opts.IsAPIKey)
	if err != nil {
		return HeadlessReadResult{}, err
	}

	var keepaliveDur time.Duration
	if opts.KeepaliveSeconds != nil {
		if *opts.KeepaliveSeconds <= 0 {
			return HeadlessReadResult{}, errors.New("keepalive_seconds must be positive")
		}
		keepaliveDur = clampTerminalRetention(time.Duration(*opts.KeepaliveSeconds) * time.Second)
	}
	headless.Touch(keepaliveDur)
	if keepaliveDur > 0 {
		TerminalSessionsMutex.Lock()
		if current := TerminalSessions[requestID]; current == session && current.Headless == headless {
			current.Retention = keepaliveDur
		}
		TerminalSessionsMutex.Unlock()
	}

	waitMS := min(max(opts.WaitMS, 0), maxHeadlessReadWaitMS)
	idleMS := defaultHeadlessIdleMS
	if opts.IdleMS != nil {
		idleMS = max(0, *opts.IdleMS)
	}
	stripANSI := true
	if opts.StripANSI != nil {
		stripANSI = *opts.StripANSI
	}

	return headless.waitAndRead(
		ctx,
		opts.Cursor,
		nil,
		opts.MaxBytes,
		time.Duration(waitMS)*time.Millisecond,
		time.Duration(idleMS)*time.Millisecond,
		stripANSI,
		true,
	)
}

// CloseHeadless closes an active headless session owned by the caller.
func CloseHeadless(requestID, userUUID string, isAPIKey bool) (bool, error) {
	_, _, err := authorizeHeadless(requestID, userUUID, isAPIKey)
	if err != nil {
		return false, err
	}
	closeSession(strings.TrimSpace(requestID))
	return true, nil
}

// ListHeadless returns active headless terminal sessions visible to the caller.
func ListHeadless(userUUID string, isAPIKey bool, clientUUID string) []HeadlessSessionSnapshot {
	clientUUID = strings.TrimSpace(clientUUID)
	type entry struct {
		snap      HeadlessSessionSnapshot
		createdAt time.Time
	}
	var items []entry

	TerminalSessionsMutex.Lock()
	for _, session := range TerminalSessions {
		if session == nil || session.Headless == nil {
			continue
		}
		if !isAPIKey && (userUUID == "" || session.UserUUID != userUUID) {
			continue
		}
		if clientUUID != "" && session.UUID != clientUUID {
			continue
		}
		h := session.Headless
		h.mu.Lock()
		snap := h.snapshotLocked(session.Agent != nil, session.CreatedAt, session.shellIntegrationEnabled())
		h.mu.Unlock()
		items = append(items, entry{snap: snap, createdAt: session.CreatedAt})
	}
	TerminalSessionsMutex.Unlock()

	sort.Slice(items, func(i, j int) bool {
		if !items[i].createdAt.Equal(items[j].createdAt) {
			return items[i].createdAt.Before(items[j].createdAt)
		}
		return items[i].snap.RequestID < items[j].snap.RequestID
	})

	result := make([]HeadlessSessionSnapshot, len(items))
	for i := range items {
		result[i] = items[i].snap
	}
	return result
}

func resolveCtrlSequence(spec string) ([]byte, error) {
	norm := strings.ToLower(strings.TrimSpace(spec))
	norm = strings.TrimPrefix(norm, "ctrl+")
	norm = strings.TrimPrefix(norm, "ctrl-")
	norm = strings.TrimPrefix(norm, "c-")
	norm = strings.TrimPrefix(norm, "^")
	switch norm {
	case "enter", "return", "cr":
		return []byte{'\r'}, nil
	case "lf", "newline":
		return []byte{'\n'}, nil
	case "tab":
		return []byte{'\t'}, nil
	case "esc", "escape", "[":
		return []byte{0x1b}, nil
	case "backspace", "bs", "?":
		return []byte{0x7f}, nil
	case "space", "@":
		return []byte{0x00}, nil
	case "\\":
		return []byte{0x1c}, nil
	case "]":
		return []byte{0x1d}, nil
	case "^":
		return []byte{0x1e}, nil
	case "_":
		return []byte{0x1f}, nil
	}
	if len(norm) == 1 && norm[0] >= 'a' && norm[0] <= 'z' {
		return []byte{norm[0] - 'a' + 1}, nil
	}
	return nil, fmt.Errorf("unsupported ctrl key %q", spec)
}

func stripANSISequences(text string) string {
	text = ansiOSCPattern.ReplaceAllString(text, "")
	text = ansiDCSPattern.ReplaceAllString(text, "")
	text = ansiCSIPattern.ReplaceAllString(text, "")
	text = ansiCharSetPat.ReplaceAllString(text, "")
	text = ansiTwoBytePat.ReplaceAllString(text, "")
	text = strings.ReplaceAll(text, "\r\n", "\n")

	var out strings.Builder
	out.Grow(len(text))
	for i := 0; i < len(text); i++ {
		b := text[i]
		if b == '\r' || (b < 0x20 && b != '\n' && b != '\t') || b == 0x7f {
			continue
		}
		out.WriteByte(b)
	}
	return strings.ToValidUTF8(out.String(), "\ufffd")
}
