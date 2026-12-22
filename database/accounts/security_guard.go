package accounts

import (
	"math"
	"strings"
	"sync"
	"time"
)

const (
	securityRateLimitWindow = 5 * time.Minute
	maxRateLimitBuckets     = 4096

	// StepUpVerificationTTL is the duration a verified 2FA step-up grant remains valid
	// for the same session token and normalized client IP.
	StepUpVerificationTTL = 5 * time.Minute

	apiKeyAuditDedupTTL = 5 * time.Minute
)

type rateLimitBucket struct {
	attempts []time.Time
	lastSeen time.Time
}

type slidingWindowLimiter struct {
	mu          sync.Mutex
	window      time.Duration
	maxAttempts int
	maxBuckets  int
	buckets     map[string]*rateLimitBucket
}

func newSlidingWindowLimiter(window time.Duration, maxAttempts int) *slidingWindowLimiter {
	return &slidingWindowLimiter{
		window:      window,
		maxAttempts: maxAttempts,
		maxBuckets:  maxRateLimitBuckets,
		buckets:     make(map[string]*rateLimitBucket),
	}
}

func (l *slidingWindowLimiter) pruneLocked(now time.Time) {
	cutoff := now.Add(-l.window)
	for k, b := range l.buckets {
		kept := b.attempts[:0]
		for _, ts := range b.attempts {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(l.buckets, k)
		} else {
			b.attempts = kept
		}
	}
}

func (l *slidingWindowLimiter) evictOldestLocked() {
	var oldestKey string
	var oldestTime time.Time
	for k, b := range l.buckets {
		if oldestKey == "" || b.lastSeen.Before(oldestTime) {
			oldestKey = k
			oldestTime = b.lastSeen
		}
	}
	if oldestKey != "" {
		delete(l.buckets, oldestKey)
	}
}

func (l *slidingWindowLimiter) Check(key string, now time.Time) (bool, int) {
	if key == "" {
		return false, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	l.pruneLocked(now)
	b, ok := l.buckets[key]
	if !ok || len(b.attempts) < l.maxAttempts {
		return false, 0
	}
	retryAfter := int(math.Ceil(b.attempts[0].Add(l.window).Sub(now).Seconds()))
	if retryAfter < 1 {
		retryAfter = 1
	}
	return true, retryAfter
}

func (l *slidingWindowLimiter) Record(key string, now time.Time) {
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	cutoff := now.Add(-l.window)
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) >= l.maxBuckets {
			l.pruneLocked(now)
		}
		if len(l.buckets) >= l.maxBuckets {
			l.evictOldestLocked()
		}
		b = &rateLimitBucket{}
		l.buckets[key] = b
	}
	kept := b.attempts[:0]
	for _, ts := range b.attempts {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	b.attempts = append(kept, now)
	b.lastSeen = now
}

func (l *slidingWindowLimiter) Reset(key string) {
	if key == "" {
		return
	}
	l.mu.Lock()
	delete(l.buckets, key)
	l.mu.Unlock()
}

func (l *slidingWindowLimiter) ResetAll() {
	l.mu.Lock()
	clear(l.buckets)
	l.mu.Unlock()
}

var (
	loginIPLimiter            = newSlidingWindowLimiter(securityRateLimitWindow, 20)
	loginAccountIPLimiter     = newSlidingWindowLimiter(securityRateLimitWindow, 8)
	loginAccountGlobalLimiter = newSlidingWindowLimiter(securityRateLimitWindow, 20)

	twoFAUserLimiter = newSlidingWindowLimiter(securityRateLimitWindow, max2FAFailedAttempts)
	twoFAIPLimiter   = newSlidingWindowLimiter(securityRateLimitWindow, 15)

	apiKeyIPLimiter   = newSlidingWindowLimiter(securityRateLimitWindow, 30)
	mcpOAuthIPLimiter = newSlidingWindowLimiter(securityRateLimitWindow, 30)
)

func normalizeGuardIP(raw string) string {
	if addr, ok := parseClientIPAddr(raw); ok {
		return addr.String()
	}
	return strings.TrimSpace(raw)
}

func normalizeGuardUsername(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

func loginAccountIPKey(username, clientIP string) string {
	u := normalizeGuardUsername(username)
	ip := normalizeGuardIP(clientIP)
	if u == "" {
		return ""
	}
	return u + "|" + ip
}

// CheckLoginRateLimit returns whether a password login attempt should be blocked
// and the number of seconds to wait before retrying.
func CheckLoginRateLimit(username, clientIP string) (bool, int) {
	now := time.Now().UTC()
	normIP := normalizeGuardIP(clientIP)
	normUser := normalizeGuardUsername(username)
	maxRetry := 0
	limited := false

	for _, check := range []struct {
		limiter *slidingWindowLimiter
		key     string
	}{
		{loginIPLimiter, normIP},
		{loginAccountIPLimiter, loginAccountIPKey(username, clientIP)},
		{loginAccountGlobalLimiter, normUser},
	} {
		if ok, retry := check.limiter.Check(check.key, now); ok {
			limited = true
			if retry > maxRetry {
				maxRetry = retry
			}
		}
	}
	return limited, maxRetry
}

// RecordLoginFailure records a failed password attempt across IP and account limiters.
func RecordLoginFailure(username, clientIP string) {
	now := time.Now().UTC()
	if normIP := normalizeGuardIP(clientIP); normIP != "" {
		loginIPLimiter.Record(normIP, now)
	}
	if key := loginAccountIPKey(username, clientIP); key != "" {
		loginAccountIPLimiter.Record(key, now)
	}
	if normUser := normalizeGuardUsername(username); normUser != "" {
		loginAccountGlobalLimiter.Record(normUser, now)
	}
}

// ResetLoginRateLimit clears account+IP failure tracking after a successful login.
func ResetLoginRateLimit(username, clientIP string) {
	if key := loginAccountIPKey(username, clientIP); key != "" {
		loginAccountIPLimiter.Reset(key)
	}
	if normUser := normalizeGuardUsername(username); normUser != "" {
		loginAccountGlobalLimiter.Reset(normUser)
	}
}

// Check2FARateLimit checks per-user and per-IP 2FA verification failure limits.
func Check2FARateLimit(userUUID, clientIP string) (bool, int) {
	now := time.Now().UTC()
	limited := false
	maxRetry := 0
	if ok, retry := twoFAUserLimiter.Check(userUUID, now); ok {
		limited = true
		if retry > maxRetry {
			maxRetry = retry
		}
	}
	if normIP := normalizeGuardIP(clientIP); normIP != "" {
		if ok, retry := twoFAIPLimiter.Check(normIP, now); ok {
			limited = true
			if retry > maxRetry {
				maxRetry = retry
			}
		}
	}
	return limited, maxRetry
}

// Record2FAFailure records a failed 2FA verification attempt.
func Record2FAFailure(userUUID, clientIP string) {
	now := time.Now().UTC()
	twoFAUserLimiter.Record(userUUID, now)
	if normIP := normalizeGuardIP(clientIP); normIP != "" {
		twoFAIPLimiter.Record(normIP, now)
	}
}

// Reset2FARateLimit clears the failed 2FA attempt history for a user.
func Reset2FARateLimit(userUUID string) {
	twoFAUserLimiter.Reset(userUUID)
}

// CheckAPIKeyRateLimit checks whether a client IP is temporarily blocked after repeated invalid Bearer tokens.
func CheckAPIKeyRateLimit(clientIP string) (bool, int) {
	normIP := normalizeGuardIP(clientIP)
	if normIP == "" {
		return false, 0
	}
	return apiKeyIPLimiter.Check(normIP, time.Now().UTC())
}

// RecordAPIKeyFailure records a rejected API key authentication attempt from clientIP.
func RecordAPIKeyFailure(clientIP string) {
	normIP := normalizeGuardIP(clientIP)
	if normIP == "" {
		return
	}
	apiKeyIPLimiter.Record(normIP, time.Now().UTC())
}

// ResetAPIKeyRateLimit clears the failed API key attempt counter for clientIP.
func ResetAPIKeyRateLimit(clientIP string) {
	normIP := normalizeGuardIP(clientIP)
	if normIP == "" {
		return
	}
	apiKeyIPLimiter.Reset(normIP)
}

// CheckMCPOAuthRateLimit checks whether a client IP is temporarily blocked after repeated invalid MCP OAuth tokens.
func CheckMCPOAuthRateLimit(clientIP string) (bool, int) {
	normIP := normalizeGuardIP(clientIP)
	if normIP == "" {
		return false, 0
	}
	return mcpOAuthIPLimiter.Check(normIP, time.Now().UTC())
}

// RecordMCPOAuthFailure records a rejected MCP OAuth access token attempt from clientIP.
func RecordMCPOAuthFailure(clientIP string) {
	normIP := normalizeGuardIP(clientIP)
	if normIP == "" {
		return
	}
	mcpOAuthIPLimiter.Record(normIP, time.Now().UTC())
}

// ResetMCPOAuthRateLimit clears the failed MCP OAuth attempt counter for clientIP.
func ResetMCPOAuthRateLimit(clientIP string) {
	normIP := normalizeGuardIP(clientIP)
	if normIP == "" {
		return
	}
	mcpOAuthIPLimiter.Reset(normIP)
}

// ResetAllSecurityRateLimits clears all in-memory security rate-limit buckets.
func ResetAllSecurityRateLimits() {
	loginIPLimiter.ResetAll()
	loginAccountIPLimiter.ResetAll()
	loginAccountGlobalLimiter.ResetAll()
	twoFAUserLimiter.ResetAll()
	twoFAIPLimiter.ResetAll()
	apiKeyIPLimiter.ResetAll()
	mcpOAuthIPLimiter.ResetAll()

	apiKeyAuditMu.Lock()
	clear(apiKeyAuditLastLogged)
	apiKeyAuditMu.Unlock()
}

type stepUpGrant struct {
	UserUUID  string
	IP        string
	ExpiresAt time.Time
}

var (
	stepUpMu     sync.Mutex
	stepUpGrants = map[string]stepUpGrant{}
)

func stepUpSessionKey(sessionToken string) string {
	if sessionToken == "" {
		return ""
	}
	if IsHashedSessionToken(sessionToken) {
		return sessionToken
	}
	return HashSessionToken(sessionToken)
}

// GrantStepUp records a temporary elevated 2FA verification window bound to sessionToken, userUUID, and clientIP.
func GrantStepUp(sessionToken, userUUID, clientIP string) time.Time {
	key := stepUpSessionKey(sessionToken)
	if key == "" || userUUID == "" {
		return time.Time{}
	}
	now := time.Now().UTC()
	expiresAt := now.Add(StepUpVerificationTTL)
	normIP := normalizeGuardIP(clientIP)

	stepUpMu.Lock()
	for k, g := range stepUpGrants {
		if now.After(g.ExpiresAt) {
			delete(stepUpGrants, k)
		}
	}
	stepUpGrants[key] = stepUpGrant{
		UserUUID:  userUUID,
		IP:        normIP,
		ExpiresAt: expiresAt,
	}
	stepUpMu.Unlock()
	return expiresAt
}

// GetStepUpExpiry returns the remaining expiration timestamp if a valid step-up grant exists
// for the given sessionToken, userUUID, and clientIP.
func GetStepUpExpiry(sessionToken, userUUID, clientIP string) (time.Time, bool) {
	key := stepUpSessionKey(sessionToken)
	if key == "" || userUUID == "" {
		return time.Time{}, false
	}
	now := time.Now().UTC()
	normIP := normalizeGuardIP(clientIP)

	stepUpMu.Lock()
	defer stepUpMu.Unlock()

	g, ok := stepUpGrants[key]
	if !ok {
		return time.Time{}, false
	}
	if now.After(g.ExpiresAt) {
		delete(stepUpGrants, key)
		return time.Time{}, false
	}
	if g.UserUUID != userUUID {
		return time.Time{}, false
	}
	if g.IP != "" && normIP != "" && g.IP != normIP {
		return time.Time{}, false
	}
	return g.ExpiresAt, true
}

// RevokeStepUpBySession removes any step-up elevation associated with sessionToken.
func RevokeStepUpBySession(sessionToken string) {
	key := stepUpSessionKey(sessionToken)
	if key == "" {
		return
	}
	stepUpMu.Lock()
	delete(stepUpGrants, key)
	stepUpMu.Unlock()
}

// RevokeStepUpByUser removes all step-up elevations belonging to userUUID.
func RevokeStepUpByUser(userUUID string) {
	if userUUID == "" {
		return
	}
	stepUpMu.Lock()
	for k, g := range stepUpGrants {
		if g.UserUUID == userUUID {
			delete(stepUpGrants, k)
		}
	}
	stepUpMu.Unlock()
}

// RevokeOtherStepUpsForUser removes step-up elevations for userUUID other than keepSession.
func RevokeOtherStepUpsForUser(userUUID, keepSession string) {
	if userUUID == "" {
		return
	}
	keepKey := stepUpSessionKey(keepSession)
	stepUpMu.Lock()
	for k, g := range stepUpGrants {
		if g.UserUUID == userUUID && k != keepKey {
			delete(stepUpGrants, k)
		}
	}
	stepUpMu.Unlock()
}

// RevokeAllStepUps clears all active step-up grants.
func RevokeAllStepUps() {
	stepUpMu.Lock()
	clear(stepUpGrants)
	stepUpMu.Unlock()
}

var (
	apiKeyAuditMu         sync.Mutex
	apiKeyAuditLastLogged = map[string]time.Time{}
)

func shouldAuditAPIKeyRejection(keyID, reason, clientIP string, now time.Time) bool {
	dedupKey := keyID + "|" + reason + "|" + normalizeGuardIP(clientIP)
	cutoff := now.Add(-apiKeyAuditDedupTTL)

	apiKeyAuditMu.Lock()
	defer apiKeyAuditMu.Unlock()

	for k, ts := range apiKeyAuditLastLogged {
		if !ts.After(cutoff) {
			delete(apiKeyAuditLastLogged, k)
		}
	}
	if last, ok := apiKeyAuditLastLogged[dedupKey]; ok && last.After(cutoff) {
		return false
	}
	if len(apiKeyAuditLastLogged) >= maxRateLimitBuckets {
		clear(apiKeyAuditLastLogged)
	}
	apiKeyAuditLastLogged[dedupKey] = now
	return true
}
