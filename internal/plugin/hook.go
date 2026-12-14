package plugin

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Calcium-Ion/moejs"
	"github.com/Calcium-Ion/moejs/engine"
	"github.com/komari-monitor/komari/pkg/jsruntime"
	"github.com/komari-monitor/komari/pkg/jsruntime/httpbody"
	"github.com/komari-monitor/komari/pkg/jsruntime/native"
)

// hookKind identifies the HTTP hook phase.
type hookKind string

const (
	hookRequest  hookKind = "request"
	hookResponse hookKind = "response"
)

// hookEntry is one registered JavaScript hook.
type hookEntry struct {
	short     string
	kind      hookKind
	fn        moejs.Value
	host      *jsruntime.Host
	matcher   *hookMatcher // nil matches every request
	bodyLimit int64        // plugin-declared maxHTTPBodyBytes (0 = default)
}

// hookMatcher optionally restricts a hook to matching requests. A nil
// matcher matches every request.
type hookMatcher struct {
	method string // optional HTTP method; "" matches any
	path   string // cleaned request path, lowercase
	prefix bool   // subtree match when the pattern ended with "*"
}

// parseHookMatcher parses a server.hook path filter: "POST /api/foo",
// "/api/foo" or "/api/foo/*". The optional leading HTTP method restricts the
// hook to one request method; a trailing "*" matches the path and its whole
// subtree; any other pattern is an exact path match.
func parseHookMatcher(pattern string) (*hookMatcher, error) {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" {
		return nil, errors.New("hook path must not be empty")
	}
	m := &hookMatcher{}
	if method, rest, ok := strings.Cut(pattern, " "); ok {
		method = strings.ToUpper(strings.TrimSpace(method))
		if isHTTPMethod(method) {
			m.method = method
			pattern = strings.TrimSpace(rest)
		}
	}
	if !strings.HasPrefix(pattern, "/") {
		return nil, fmt.Errorf("hook path %q must start with /", pattern)
	}
	if strings.HasSuffix(pattern, "*") {
		m.prefix = true
		pattern = strings.TrimSuffix(pattern, "*")
	}
	pattern = strings.TrimRight(pattern, "/")
	if pattern == "" {
		if m.prefix {
			return m, nil // "/*" matches every path
		}
		return nil, fmt.Errorf("hook path %q is invalid", pattern)
	}
	if !filepath.IsLocal(strings.TrimPrefix(pattern, "/")) {
		return nil, fmt.Errorf("hook path %q contains invalid segments", pattern)
	}
	m.path = strings.ToLower(pattern)
	return m, nil
}

// matchesPath reports whether a request path matches the filter. A nil
// matcher matches everything.
func (m *hookMatcher) matchesPath(path string) bool {
	if m == nil {
		return true
	}
	if path == "" {
		path = "/"
	}
	path = strings.ToLower(path)
	if m.prefix {
		return path == m.path || strings.HasPrefix(path, m.path+"/")
	}
	return path == m.path
}

// matches reports whether the request matches the filter. A nil matcher
// matches everything.
func (m *hookMatcher) matches(r *http.Request) bool {
	if m == nil {
		return true
	}
	if m.method != "" && r.Method != m.method {
		return false
	}
	return m.matchesPath(r.URL.Path)
}

// isHTTPMethod reports whether s is a known HTTP request method.
func isHTTPMethod(s string) bool {
	switch s {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodOptions:
		return true
	default:
		return false
	}
}

// matches reports whether the hook applies to the request: no matcher, or a
// matching filter.
func (h *hookEntry) matches(r *http.Request) bool {
	return h.matcher == nil || h.matcher.matches(r)
}

// filterHookEntries returns entries matching pred without mutating hooks.
func filterHookEntries(hooks []*hookEntry, match func(*hookEntry) bool) []*hookEntry {
	if len(hooks) == 0 {
		return nil
	}
	allMatch := true
	for _, hook := range hooks {
		if !match(hook) {
			allMatch = false
			break
		}
	}
	if allMatch {
		return hooks
	}
	kept := make([]*hookEntry, 0, len(hooks))
	for _, hook := range hooks {
		if match(hook) {
			kept = append(kept, hook)
		}
	}
	return kept
}

// filterHooks returns the hooks matching the request without mutating hooks.
func filterHooks(hooks []*hookEntry, r *http.Request) []*hookEntry {
	return filterHookEntries(hooks, func(h *hookEntry) bool { return h.matches(r) })
}

// maxHookBodyLimit returns the body read limit for the request hooks that
// will run: the largest plugin-declared maxHTTPBodyBytes, or the default
// when no hook declares a limit.
func maxHookBodyLimit(hooks []*hookEntry) int64 {
	var limit int64
	for _, hook := range hooks {
		if hook.bodyLimit > limit {
			limit = hook.bodyLimit
		}
	}
	if limit < 1 {
		return defaultMaxHTTPBodyBytes
	}
	return limit
}

// wrapHandler installs the hook chain around the application handler. WebSocket
// upgrades pass through untouched because the response cannot be buffered.
// Hooks with a path/method filter only run for matching requests; unfiltered
// requests skip both the hook chain and its body buffering.
func (m *Manager) wrapHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isUpgradeRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		reqHooks := filterHooks(m.hooksOf(hookRequest), r)
		respHooks := filterHooks(m.hooksOf(hookResponse), r)
		if len(reqHooks) == 0 && len(respHooks) == 0 {
			next.ServeHTTP(w, r)
			return
		}

		req := r
		if len(reqHooks) > 0 {
			body, err := httpbody.ReadAll(r.Body, maxHookBodyLimit(reqHooks))
			if err != nil {
				http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
				return
			}
			for _, hook := range reqHooks {
				body, err = m.runRequestHook(req, body, hook)
				if err != nil {
					m.logHookError(hook, err)
					http.Error(w, "plugin request hook failed", http.StatusInternalServerError)
					return
				}
			}
			req = requestWithBody(req, body)
		}

		if len(respHooks) == 0 {
			next.ServeHTTP(w, req)
			return
		}
		bw := newResponseBuffer(w, maxHookBufferBytes, false)
		next.ServeHTTP(bw, req)
		for _, hook := range respHooks {
			if err := m.runResponseHook(req, bw, hook); err != nil {
				m.logHookError(hook, err)
			}
		}
		bw.flush(nil)
	})
}

// runRequestHook runs one request hook on its plugin event loop, applies the
// JS-side modifications to the request, and returns the (possibly replaced)
// request body.
func (m *Manager) runRequestHook(r *http.Request, body []byte, h *hookEntry) ([]byte, error) {
	nextBody := body
	var hookErr error
	queued, timedOut := runHookTurn(h.host, "plugin request hook "+h.short, func(vm *moejs.Runtime) {
		reqObj := hookRequestObject(vm, r, nextBody)
		hookErr = h.host.RunJob(vm, "plugin request hook "+h.short, func() error {
			_, err := vm.CallFunction(h.fn, moejs.Undefined(), engine.ObjectValue(reqObj))
			return err
		})
		if hookErr != nil {
			return
		}
		if value := native.Get(vm, reqObj, "method"); !value.IsUndefined() {
			if method := strings.ToUpper(strings.TrimSpace(native.String(vm, value))); method != "" {
				r.Method = method
			}
		}
		if value := native.Get(vm, reqObj, "url"); !value.IsUndefined() {
			if raw := strings.TrimSpace(native.String(vm, value)); raw != "" {
				if parsed, err := url.Parse(raw); err == nil {
					r.URL = parsed
					r.RequestURI = raw
				}
			}
		}
		if value := native.Get(vm, reqObj, "headers"); !value.IsUndefined() {
			var raw map[string]any
			if err := native.ExportTo(vm, value, &raw); err == nil {
				r.Header = normalizeHeader(raw)
			}
		}
		if value := native.Get(vm, reqObj, "body"); !value.IsUndefined() {
			nextBody = []byte(native.String(vm, value))
		}
	})
	if !queued {
		return body, errors.New("plugin runtime is closed")
	}
	if timedOut {
		return body, errors.New("plugin request hook timed out")
	}
	return nextBody, hookErr
}

// runResponseHook runs one response hook on its plugin event loop and applies
// the JS-side modifications to the captured response.
func (m *Manager) runResponseHook(r *http.Request, bw *responseBuffer, h *hookEntry) error {
	var hookErr error
	queued, timedOut := runHookTurn(h.host, "plugin response hook "+h.short, func(vm *moejs.Runtime) {
		resObj := hookResponseObject(vm, bw)
		hookErr = h.host.RunJob(vm, "plugin response hook "+h.short, func() error {
			_, err := vm.CallFunction(h.fn, moejs.Undefined(), engine.ObjectValue(hookRequestObject(vm, r, nil)), engine.ObjectValue(resObj))
			return err
		})
		if hookErr != nil {
			return
		}
		status := bw.status()
		if value := native.Get(vm, resObj, "statusCode"); !value.IsUndefined() {
			status = int(native.Int(vm, value))
		}
		header := bw.Header().Clone()
		if value := native.Get(vm, resObj, "headers"); !value.IsUndefined() {
			var raw map[string]any
			if err := native.ExportTo(vm, value, &raw); err == nil {
				header = normalizeHeader(raw)
			}
		}
		responseBody := bw.bodyBytes()
		if value := native.Get(vm, resObj, "body"); !value.IsUndefined() {
			responseBody = []byte(native.String(vm, value))
		}
		bw.apply(status, header, responseBody)
	})
	if !queued {
		return errors.New("plugin runtime is closed")
	}
	if timedOut {
		return errors.New("plugin response hook timed out")
	}
	if bw.passedThrough() {
		_, _ = m.logStore(h.short).Write([]byte(
			fmt.Sprintf("[plugin] response exceeded the %d-byte hook buffer limit and was sent to the client unmodified\n", maxHookBufferBytes)))
	}
	return hookErr
}

// runHookTurn queues one hook callback on the plugin event loop and waits
// for it with the runtime timeout. It reports whether the job was queued and
// whether it timed out.
func runHookTurn(host *jsruntime.Host, name string, job func(vm *moejs.Runtime)) (queued, timedOut bool) {
	return runHookTurnTimeout(host, name, host.Timeout(), job)
}

// runHookTurnTimeout is runHookTurn with an explicit wait budget. The
// callback keeps running on the plugin loop after a timeout; the waiter gives
// up and the caller falls back to passing the message through.
func runHookTurnTimeout(host *jsruntime.Host, name string, timeout time.Duration, job func(vm *moejs.Runtime)) (queued, timedOut bool) {
	done := make(chan struct{})
	if !host.RunOnLoop(func(vm *moejs.Runtime) {
		defer close(done)
		job(vm)
	}) {
		return false, false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true, false
	case <-timer.C:
		return true, true
	}
}

func (m *Manager) logHookError(h *hookEntry, err error) {
	_, _ = m.logStore(h.short).Write([]byte("[plugin] hook error: " + err.Error() + "\n"))
}

// hookRequestObject builds the mutable JS request object.
func hookRequestObject(vm *moejs.Runtime, r *http.Request, body []byte) *engine.Object {
	req := vm.Realm().NewObject()
	_ = native.Set(vm, req, "method", r.Method)
	_ = native.Set(vm, req, "url", r.URL.RequestURI())
	_ = native.Set(vm, req, "headers", headerToMap(r.Header))
	query := make(map[string]string, len(r.URL.Query()))
	for name, values := range r.URL.Query() {
		query[name] = strings.Join(values, ",")
	}
	_ = native.Set(vm, req, "query", query)
	_ = native.Set(vm, req, "body", string(body))
	_ = native.Set(vm, req, "context", hookRequestContext(vm, r))
	return req
}

// hookResponseObject builds the mutable JS response object from the captured
// response.
func hookResponseObject(vm *moejs.Runtime, bw *responseBuffer) *engine.Object {
	res := vm.Realm().NewObject()
	_ = native.Set(vm, res, "statusCode", bw.status())
	_ = native.Set(vm, res, "statusMessage", "")
	_ = native.Set(vm, res, "headers", headerToMap(bw.Header()))
	_ = native.Set(vm, res, "body", string(bw.bodyBytes()))
	return res
}

func requestWithBody(r *http.Request, body []byte) *http.Request {
	clone := r.Clone(r.Context())
	clone.Body = io.NopCloser(bytes.NewReader(body))
	clone.ContentLength = int64(len(body))
	return clone
}

func normalizeHeader(raw map[string]any) http.Header {
	header := make(http.Header, len(raw))
	for name, value := range raw {
		switch values := value.(type) {
		case string:
			header.Set(name, values)
		case []any:
			for _, item := range values {
				header.Add(name, fmt.Sprint(item))
			}
		case []string:
			for _, item := range values {
				header.Add(name, item)
			}
		default:
			header.Set(name, fmt.Sprint(value))
		}
	}
	return header
}

func headerToMap(header http.Header) map[string]any {
	out := make(map[string]any, len(header))
	for name, values := range header {
		if len(values) == 1 {
			out[strings.ToLower(name)] = values[0]
		} else {
			out[strings.ToLower(name)] = values
		}
	}
	return out
}

// isUpgradeRequest reports whether r is a genuine protocol-upgrade request:
// both Connection: upgrade and an Upgrade header must be present (RFC 9110 §7.8).
func isUpgradeRequest(r *http.Request) bool {
	if r.Header.Get("Upgrade") == "" {
		return false
	}
	for _, token := range strings.Split(r.Header.Get("Connection"), ",") {
		if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
			return true
		}
	}
	return false
}

// responseBuffer captures status/headers/body so response hooks or HTML
// injection can modify them before forwarding to the real ResponseWriter.
//
// When htmlOnly is true, non-HTML responses switch immediately to passthrough
// once their Content-Type is known (from the header or http.DetectContentType).
// Streaming responses (SSE / MJPEG / chunked feeds) switch to passthrough on
// the first Flush(), and responses exceeding limit pass through unmodified.
type responseBuffer struct {
	mu          sync.Mutex
	header      http.Header
	statusCode  int
	body        bytes.Buffer
	wroteHeader bool
	htmlOnly    bool
	html        bool
	streaming   bool // switched to passthrough
	forwarded   bool // status/headers already sent to underlying writer
	hijacked    bool
	limit       int
	overflowed  bool // buffering abandoned because body exceeded limit
	underlying  http.ResponseWriter
}

func newResponseBuffer(w http.ResponseWriter, limit int, htmlOnly bool) *responseBuffer {
	return &responseBuffer{header: make(http.Header), limit: limit, htmlOnly: htmlOnly, underlying: w}
}

func (b *responseBuffer) passedThrough() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.overflowed
}

func (b *responseBuffer) Header() http.Header { return b.header }

func (b *responseBuffer) WriteHeader(code int) {
	b.mu.Lock()
	if b.streaming {
		if b.forwarded || b.hijacked {
			b.mu.Unlock()
			return
		}
		b.forwarded = true
		header := b.header.Clone()
		b.mu.Unlock()
		b.writeThrough(code, header)
		return
	}
	if !b.wroteHeader {
		b.statusCode = code
		b.wroteHeader = true
	}
	if b.htmlOnly {
		if ct := b.header.Get("Content-Type"); ct != "" && !isHTMLContentType(ct) {
			status, header, buffered, ok := b.enterPassthroughLocked(false)
			b.mu.Unlock()
			if ok {
				b.writeThrough(status, header)
				if len(buffered) > 0 {
					_, _ = b.underlying.Write(buffered)
				}
			}
			return
		}
	}
	b.mu.Unlock()
}

func (b *responseBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	if b.streaming {
		b.mu.Unlock()
		return b.underlying.Write(p)
	}
	if !b.wroteHeader {
		b.statusCode = http.StatusOK
		b.wroteHeader = true
	}
	if b.htmlOnly && !b.html {
		ct := b.header.Get("Content-Type")
		if ct == "" {
			ct = sniffContentType(b.body.Bytes(), p)
			if ct != "" {
				b.header.Set("Content-Type", ct)
			}
		}
		if ct != "" {
			if !isHTMLContentType(ct) {
				status, header, buffered, ok := b.enterPassthroughLocked(false)
				b.mu.Unlock()
				if ok {
					b.writeThrough(status, header)
					if len(buffered) > 0 {
						_, _ = b.underlying.Write(buffered)
					}
				}
				return b.underlying.Write(p)
			}
			b.html = true
		}
	}
	if b.body.Len()+len(p) > b.limit {
		status, header, buffered, ok := b.enterPassthroughLocked(true)
		b.mu.Unlock()
		if ok {
			b.writeThrough(status, header)
			if len(buffered) > 0 {
				_, _ = b.underlying.Write(buffered)
			}
		}
		return b.underlying.Write(p)
	}
	n, err := b.body.Write(p)
	b.mu.Unlock()
	return n, err
}

func (b *responseBuffer) enterPassthroughLocked(overflow bool) (int, http.Header, []byte, bool) {
	if b.streaming || b.hijacked {
		return 0, nil, nil, false
	}
	b.streaming = true
	b.forwarded = true
	if overflow {
		b.overflowed = true
	}
	status := b.statusCode
	if !b.wroteHeader {
		status = http.StatusOK
	}
	return status, b.header.Clone(), append([]byte(nil), b.body.Bytes()...), true
}

func (b *responseBuffer) status() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.wroteHeader {
		return http.StatusOK
	}
	return b.statusCode
}

func (b *responseBuffer) bodyBytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.body.Bytes()...)
}

func (b *responseBuffer) apply(status int, header http.Header, body []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.streaming {
		return
	}
	bodyChanged := !bytes.Equal(body, b.body.Bytes())
	b.statusCode = status
	b.wroteHeader = true
	b.header = header
	b.body.Reset()
	_, _ = b.body.Write(body)
	if bodyChanged {
		b.header.Del("Content-Length")
	}
}

// flush finalizes a buffered response. An optional transform may inspect or
// replace headers and body right before writing to the underlying writer.
func (b *responseBuffer) flush(transform func(header http.Header, body []byte) []byte) {
	b.mu.Lock()
	status, header, body, ok := b.enterPassthroughLocked(false)
	b.mu.Unlock()
	if !ok {
		return
	}
	if transform != nil {
		body = transform(header, body)
	}
	b.writeThrough(status, header)
	_, _ = b.underlying.Write(body)
}

func (b *responseBuffer) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	b.mu.Lock()
	b.hijacked = true
	b.mu.Unlock()
	hijacker, ok := b.underlying.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("plugin response buffer does not support hijacking")
	}
	return hijacker.Hijack()
}

func (b *responseBuffer) Flush() {
	b.mu.Lock()
	status, header, body, ok := b.enterPassthroughLocked(false)
	b.mu.Unlock()
	if ok {
		b.writeThrough(status, header)
		if len(body) > 0 {
			_, _ = b.underlying.Write(body)
		}
	}
	if flusher, ok := b.underlying.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (b *responseBuffer) writeThrough(status int, header http.Header) {
	for name, values := range header {
		for _, value := range values {
			b.underlying.Header().Add(name, value)
		}
	}
	b.underlying.WriteHeader(status)
}

func (b *responseBuffer) ReadFrom(r io.Reader) (int64, error) {
	// Hide ReadFrom so io.Copy uses Write instead of dispatching back here.
	return io.Copy(struct{ io.Writer }{b}, r)
}

func (b *responseBuffer) CloseNotify() <-chan bool {
	if notifier, ok := b.underlying.(interface{ CloseNotify() <-chan bool }); ok {
		return notifier.CloseNotify()
	}
	return nil
}

var (
	_ http.ResponseWriter = (*responseBuffer)(nil)
	_ http.Hijacker       = (*responseBuffer)(nil)
	_ http.Flusher        = (*responseBuffer)(nil)
)
