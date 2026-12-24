package terminal

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/web/connection"
)

type TerminalSession struct {
	UUID             string
	UserUUID         string
	Browser          *connection.SafeConn
	BrowserClientID  string
	Agent            *connection.SafeConn
	Headless         *HeadlessEndpoint
	RequesterIp      string
	CreatedAt        time.Time
	Forwarding       bool
	ShellIntegration *bool
	Retention        time.Duration
	Cwd              string
	// browserPump / agentPump 确保同一条 SafeConn 至多只启动一个读循环协程；
	// forwardStop 在单边断线或正常结束时关闭，唤醒当前活跃的 ForwardTerminal。
	browserPump *connection.SafeConn
	agentPump   *connection.SafeConn
	forwardStop chan struct{}
	// CleanupTimer bounds how long a suspended session waits for a reconnect.
	// cleanupGen 与 cleanupDeadline 保证每次挂起只使用一个固定截止时间，
	// 不会因对端在反代/网络空闲断开后反复重连而无限续期，也避免旧定时器回调误杀新恢复的会话。
	CleanupTimer    *time.Timer
	cleanupGen      uint64
	cleanupDeadline time.Time

	// controlMu 串行化同一会话的 ready/abort 控制状态转换。锁序固定为
	// session.controlMu -> TerminalSessionsMutex；不得与 auditMu 嵌套。
	// 其临界区内只做一次有界 socket 写/事件派发，绝不持 TerminalSessionsMutex 写 socket。
	controlMu sync.Mutex

	// 审计日志单条聚合状态：同一终端会话只写入一条日志，在重连/挂起/结束时原地更新。
	// 锁顺序固定为 session.auditMu -> TerminalSessionsMutex，严禁反向加锁。
	auditMu          sync.Mutex
	auditLogID       uint
	auditClient      string
	auditDuration    time.Duration
	auditConnects    int
	auditStartedAt   time.Time
	auditEndReason   string
	activeForwarders int
}

type terminalAuditSnapshot struct {
	logID       uint
	clientLabel string
	terminalID  string
	status      string
	duration    time.Duration
	connects    int
	startedAt   time.Time
	endedAt     time.Time
}

func formatTerminalAuditMessage(s terminalAuditSnapshot) string {
	parts := make([]string, 0, 5)
	if s.clientLabel != "" {
		parts = append(parts, "client="+s.clientLabel)
	}
	parts = append(parts, "terminal_id="+s.terminalID)
	if s.status != "" {
		parts = append(parts, "status="+s.status)
	}
	if s.status != "active" || s.duration > 0 {
		parts = append(parts, "duration="+s.duration.Round(time.Millisecond).String())
	}
	if s.connects > 1 {
		parts = append(parts, fmt.Sprintf("reconnects=%d", s.connects-1))
	}
	summary := "Terminal session: " + strings.Join(parts, ", ")
	if !s.startedAt.IsZero() {
		timeParts := []string{"Started: " + s.startedAt.In(time.Local).Format("2006-01-02 15:04:05")}
		if !s.endedAt.IsZero() {
			timeParts = append(timeParts, "Ended: "+s.endedAt.In(time.Local).Format("2006-01-02 15:04:05"))
		}
		return auditlog.JoinLines(summary, strings.Join(timeParts, ", "))
	}
	return summary
}

// finalizeSessionAudit updates the session's single audit log row when the
// session ends while idle/suspended (no ForwardTerminal goroutine running).
// Must be called WITHOUT holding TerminalSessionsMutex.
func finalizeSessionAudit(id string, session *TerminalSession) {
	if session == nil {
		return
	}
	session.auditMu.Lock()
	defer session.auditMu.Unlock()

	if session.auditLogID == 0 {
		return
	}

	TerminalSessionsMutex.Lock()
	active := session.activeForwarders
	duration := session.auditDuration
	connects := session.auditConnects
	startedAt := session.auditStartedAt
	reason := session.auditEndReason
	TerminalSessionsMutex.Unlock()

	if active > 0 {
		return
	}
	if reason == "" {
		reason = "closed"
	}
	auditlog.UpdateMessage(session.auditLogID, formatTerminalAuditMessage(terminalAuditSnapshot{
		logID:       session.auditLogID,
		clientLabel: session.auditClient,
		terminalID:  id,
		status:      reason,
		duration:    duration,
		connects:    connects,
		startedAt:   startedAt,
		endedAt:     time.Now().UTC(),
	}))
}

var TerminalSessionsMutex = &sync.Mutex{}
var TerminalSessions = make(map[string]*TerminalSession)

// 与 v2 事件队列 TTL 对齐：意外断开后，会话在这段时间内可被重连复用。
var terminalSessionRetention = 30 * time.Minute

const (
	minTerminalRetention = 10 * time.Second
	maxTerminalRetention = 24 * time.Hour
)

func clampTerminalRetention(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if d < minTerminalRetention {
		return minTerminalRetention
	}
	if d > maxTerminalRetention {
		return maxTerminalRetention
	}
	return d
}

func (s *TerminalSession) retentionDuration() time.Duration {
	if s != nil && s.Retention > 0 {
		return s.Retention
	}
	return terminalSessionRetention
}

func (s *TerminalSession) retentionSeconds() int {
	d := s.retentionDuration()
	if d <= 0 {
		return 0
	}
	return int(d / time.Second)
}

// scheduleCleanup 在会话首次进入挂起态时安排回收定时器。
// 已处于挂起倒计时中时不再重置截止时间，避免对端反复断线重连导致会话无限续期；
// 只有双方重新全部就位调用 stopCleanup 后，下一次挂起才会获得新的保留窗口。
func scheduleCleanup(id string, session *TerminalSession) {
	if session == nil {
		return
	}
	if session.CleanupTimer != nil && !session.cleanupDeadline.IsZero() {
		return
	}
	if session.CleanupTimer != nil {
		session.CleanupTimer.Stop()
	}
	retention := session.retentionDuration()
	session.cleanupGen++
	gen := session.cleanupGen
	session.cleanupDeadline = time.Now().Add(retention)
	session.CleanupTimer = time.AfterFunc(retention, func() {
		var browser, agent *connection.SafeConn
		var headless *HeadlessEndpoint

		TerminalSessionsMutex.Lock()
		if current, ok := TerminalSessions[id]; !ok || current != session || session.cleanupGen != gen {
			TerminalSessionsMutex.Unlock()
			return
		}
		if (session.Browser != nil || session.Headless != nil) && session.Agent != nil {
			TerminalSessionsMutex.Unlock()
			return
		}
		session.CleanupTimer = nil
		session.cleanupDeadline = time.Time{}
		browser, agent, headless = session.Browser, session.Agent, session.Headless
		if session.auditEndReason == "" {
			session.auditEndReason = "expired"
		}
		if session.UUID != "" {
			recordTerminatedSessionWithRetentionLocked(id, session.UUID, retention)
		}
		delete(TerminalSessions, id)
		TerminalSessionsMutex.Unlock()

		finalizeSessionAudit(id, session)
		if headless != nil {
			headless.Close()
		}

		// 等不到重连：告诉仍在线的对端这是终态，别再等了。
		if browser != nil {
			notifyTerminate(browser)
			_ = browser.Close()
		}
		if agent != nil {
			notifyTerminate(agent)
			_ = agent.Close()
		}
	})
}

func stopCleanup(session *TerminalSession) {
	if session == nil {
		return
	}
	session.cleanupGen++
	session.cleanupDeadline = time.Time{}
	if session.CleanupTimer != nil {
		session.CleanupTimer.Stop()
		session.CleanupTimer = nil
	}
}

func suspendSide(id string, conn *connection.SafeConn, matchBrowser bool) {
	if conn == nil {
		return
	}
	TerminalSessionsMutex.Lock()
	session, ok := TerminalSessions[id]
	if !ok || session == nil ||
		(matchBrowser && session.Browser != conn) ||
		(!matchBrowser && session.Agent != conn) {
		TerminalSessionsMutex.Unlock()
		return
	}
	var survivor *connection.SafeConn
	var disconnectedHeadless *HeadlessEndpoint
	clientUUID := ""
	shellIntegration := true
	retentionSec := 0
	if matchBrowser {
		session.Browser = nil
		session.BrowserClientID = ""
		survivor = session.Agent
	} else {
		session.Agent = nil
		survivor = session.Browser
		disconnectedHeadless = session.Headless
		if survivor != nil || disconnectedHeadless != nil {
			clientUUID = session.UUID
			shellIntegration = session.shellIntegrationEnabled()
			retentionSec = session.retentionSeconds()
		}
	}
	session.Forwarding = false
	stopForwardWaitLocked(session)
	scheduleCleanup(id, session)
	TerminalSessionsMutex.Unlock()

	_ = conn.Close()
	if disconnectedHeadless != nil {
		disconnectedHeadless.markAgentDisconnected()
	}
	// 持全局表锁期间不写 socket：写入可能阻塞，会拖住整个会话表。controlMu
	// 则把 abort 与后续 reattach 的 ready 串行化：若 reattach 已经先发出 ready，
	// 这里的复核会看到被摘除槽位不再为空，旧 abort 不得后发覆盖新 ready。
	if survivor != nil {
		session.controlMu.Lock()
		defer session.controlMu.Unlock()
		TerminalSessionsMutex.Lock()
		current := TerminalSessions[id]
		alive := current == session
		if alive {
			if matchBrowser {
				alive = current.Browser == nil && current.Agent == survivor
			} else {
				alive = current.Agent == nil && current.Browser == survivor
			}
		}
		TerminalSessionsMutex.Unlock()
		if !alive {
			return
		}
		notifyAbort(survivor)
	}
	// 浏览器/无头会话仍在线而被控端掉线时，主动重发终端请求唤醒被控端（兼容不自动重连的旧版 Agent）。
	if clientUUID != "" {
		dispatchTerminalRequest(clientUUID, id, shellIntegration, retentionSec, sessionCwd(id))
	}
}

func (s *TerminalSession) shellIntegrationEnabled() bool {
	if s == nil || s.ShellIntegration == nil {
		return true
	}
	return *s.ShellIntegration
}

func sessionShellIntegrationEnabled(id string) bool {
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()
	return TerminalSessions[id].shellIntegrationEnabled()
}

func sessionRetentionSeconds(id string) int {
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()
	return TerminalSessions[id].retentionSeconds()
}

func sessionCwd(id string) string {
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()
	if s := TerminalSessions[id]; s != nil {
		return s.Cwd
	}
	return ""
}

func suspendBrowser(id string, conn *connection.SafeConn) { suspendSide(id, conn, true) }
func suspendAgent(id string, conn *connection.SafeConn)   { suspendSide(id, conn, false) }

// closeSession 结束会话：给两端发 terminate 并清理。terminate 是终态，
// 收到的一方不会再重连，所以这里可以直接关闭连接。
func closeSession(id string) {
	closeSessionIfCurrent(id, nil)
}

// closeSessionIfCurrent 与 closeSession 相同，但当 conn 非空时要求发起方仍是
// 会话当前附着的连接：同 client_id 重连替换旧连接后，旧连接读循环随后发出的
// terminate 不得误杀新世代已恢复的会话。
func closeSessionIfCurrent(id string, conn *connection.SafeConn) {
	var browser, agent *connection.SafeConn
	var headless *HeadlessEndpoint
	var closedSession *TerminalSession

	TerminalSessionsMutex.Lock()
	if session, ok := TerminalSessions[id]; ok && session != nil {
		if conn != nil && session.Browser != conn && session.Agent != conn {
			TerminalSessionsMutex.Unlock()
			return
		}
		stopCleanup(session)
		if session.auditEndReason == "" {
			session.auditEndReason = "closed"
		}
		stopForwardWaitLocked(session)
		browser, agent, headless = session.Browser, session.Agent, session.Headless
		closedSession = session
		if session.UUID != "" {
			recordTerminatedSessionWithRetentionLocked(id, session.UUID, session.retentionDuration())
		}
		delete(TerminalSessions, id)
	}
	TerminalSessionsMutex.Unlock()

	finalizeSessionAudit(id, closedSession)
	if headless != nil {
		headless.Close()
	}

	if browser != nil {
		notifyTerminate(browser)
		_ = browser.Close()
	}
	if agent != nil {
		notifyTerminate(agent)
		_ = agent.Close()
	}
}

func canAttachBrowserLocked(session *TerminalSession, clientUUID, userUUID string, apiKey bool, clientID string) (allowed bool, alreadyAttached bool) {
	if session == nil || session.Headless != nil || session.UUID != clientUUID || (!apiKey && (userUUID == "" || session.UserUUID != userUUID)) {
		return false, false
	}
	if session.Browser != nil && (clientID == "" || session.BrowserClientID != clientID) {
		return false, true
	}
	return true, false
}

func hasAttachedAgent(id string) bool {
	TerminalSessionsMutex.Lock()
	defer TerminalSessionsMutex.Unlock()
	session := TerminalSessions[id]
	return session != nil && session.Agent != nil
}

func attachBrowser(id, clientUUID, userUUID string, apiKey bool, conn *connection.SafeConn) (*TerminalSession, bool) {
	session, _, ok := attachBrowserWithClientID(id, clientUUID, userUUID, apiKey, conn, "")
	return session, ok
}

func attachBrowserWithClientID(id, clientUUID, userUUID string, apiKey bool, conn *connection.SafeConn, clientID string) (*TerminalSession, bool, bool) {
	TerminalSessionsMutex.Lock()
	session, ok := TerminalSessions[id]
	if allowed, _ := canAttachBrowserLocked(session, clientUUID, userUUID, apiKey, clientID); !ok || !allowed {
		TerminalSessionsMutex.Unlock()
		return nil, false, false
	}
	oldBrowser := session.Browser
	oldAgent := session.Agent
	session.Browser = conn
	session.BrowserClientID = clientID
	session.Forwarding = false
	startPump := conn != nil && session.browserPump != conn
	if startPump {
		session.browserPump = conn
	}
	stopForwardWaitLocked(session)
	if oldAgent != nil {
		stopCleanup(session)
	} else {
		scheduleCleanup(id, session)
	}
	TerminalSessionsMutex.Unlock()

	if oldBrowser != nil && oldBrowser != conn {
		_ = oldBrowser.Close()
	}
	if startPump {
		go pumpBrowserFrames(id, conn)
	}
	// 重连的浏览器要立刻知道自己回到了哪一步：被控端已在位就算就绪；
	// 同时通知被控端浏览器已恢复，便于被控端立即取消本地挂起倒计时（旧版被控端会前向兼容忽略 ready）。
	// ready 与迟到的 abort 走同一个 controlMu 序列；发送前复核双边仍是目标连接。
	if oldAgent != nil {
		session.controlMu.Lock()
		TerminalSessionsMutex.Lock()
		current := TerminalSessions[id]
		stillCurrent := current == session && current.Browser == conn && current.Agent == oldAgent
		TerminalSessionsMutex.Unlock()
		if stillCurrent {
			notifyReady(conn)
			notifyReady(oldAgent)
		}
		session.controlMu.Unlock()
	}
	return session, oldAgent != nil, true
}

func attachAgent(id string, conn *connection.SafeConn) (*TerminalSession, bool) {
	TerminalSessionsMutex.Lock()
	session, ok := TerminalSessions[id]
	if !ok || session == nil {
		TerminalSessionsMutex.Unlock()
		return nil, false
	}
	oldAgent := session.Agent
	oldBrowser := session.Browser
	headless := session.Headless
	session.Agent = conn
	session.Forwarding = false
	startPump := conn != nil && session.agentPump != conn
	if startPump {
		session.agentPump = conn
	}
	stopForwardWaitLocked(session)
	if oldBrowser != nil || headless != nil {
		stopCleanup(session)
	} else {
		scheduleCleanup(id, session)
	}
	TerminalSessionsMutex.Unlock()

	if oldAgent != nil && oldAgent != conn {
		_ = oldAgent.Close()
	}
	if startPump {
		go pumpAgentFrames(id, conn)
	}
	// 被控端就位：浏览器可以停止等待，转发随即开始。ready 与迟到的 abort
	// 走同一个 controlMu 序列；发送前复核双边仍是目标连接。
	if oldBrowser != nil {
		session.controlMu.Lock()
		TerminalSessionsMutex.Lock()
		current := TerminalSessions[id]
		stillCurrent := current == session && current.Agent == conn && current.Browser == oldBrowser
		TerminalSessionsMutex.Unlock()
		if stillCurrent {
			notifyReady(oldBrowser)
		}
		session.controlMu.Unlock()
	} else if headless != nil {
		session.controlMu.Lock()
		TerminalSessionsMutex.Lock()
		current := TerminalSessions[id]
		stillCurrent := current == session && current.Agent == conn && current.Headless == headless
		TerminalSessionsMutex.Unlock()
		if stillCurrent {
			notifyReady(conn)
			cols, rows := headless.Dimensions()
			if cols > 0 && rows > 0 {
				_ = conn.WriteJSON(struct {
					Type string `json:"type"`
					Cols int    `json:"cols"`
					Rows int    `json:"rows"`
				}{Type: controlTypeResize, Cols: cols, Rows: rows})
			}
		}
		session.controlMu.Unlock()
		headless.markAgentReady()
	}
	return session, true
}

func maybeStartForwarding(id string) {
	TerminalSessionsMutex.Lock()
	session, ok := TerminalSessions[id]
	if !ok || session == nil || session.Browser == nil || session.Agent == nil || session.Forwarding {
		TerminalSessionsMutex.Unlock()
		return
	}
	session.Forwarding = true
	browser, agent := session.Browser, session.Agent
	TerminalSessionsMutex.Unlock()
	go ForwardTerminal(id, browser, agent)
}

func stopForwardWaitLocked(session *TerminalSession) {
	if session.forwardStop != nil {
		close(session.forwardStop)
		session.forwardStop = nil
	}
}
