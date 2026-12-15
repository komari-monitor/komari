package oauth

import (
	"sync"
	"time"

	"github.com/komari-monitor/komari/internal/ttlcache"
	"github.com/komari-monitor/komari/utils"
)

const (
	// FlowStateTTL is the lifetime of single-use OAuth state and binding intents.
	FlowStateTTL = 5 * time.Minute
	// Pending2FATTL is the lifetime of a pending OAuth 2FA verification challenge.
	Pending2FATTL = 5 * time.Minute
)

// Pending2FA stores the server-side state of a user who authenticated via OAuth
// and still needs to complete Komari's second-factor verification before a
// session is created.
type Pending2FA struct {
	UserUUID     string
	Username     string
	ProviderName string
	SSOID        string
	CreatedAt    time.Time
}

var (
	flowMu        sync.Mutex
	bindingStates = ttlcache.New[string, string](FlowStateTTL)
	pending2FACache = ttlcache.New[string, Pending2FA](Pending2FATTL)
)

// RegisterBindingState associates a single-use OAuth state value with the
// authenticated user UUID that initiated account binding via POST + 2FA.
func RegisterBindingState(state, userUUID string) {
	if state == "" || userUUID == "" {
		return
	}
	flowMu.Lock()
	bindingStates.Set(state, userUUID, FlowStateTTL)
	flowMu.Unlock()
}

// ConsumeBindingState atomically looks up and removes a registered binding state.
func ConsumeBindingState(state string) (string, bool) {
	if state == "" {
		return "", false
	}
	flowMu.Lock()
	defer flowMu.Unlock()
	userUUID, ok := bindingStates.Get(state)
	if !ok {
		return "", false
	}
	bindingStates.Delete(state)
	return userUUID, true
}

// CreatePending2FA records a short-lived pending OAuth 2FA challenge and
// returns the opaque token to store in an HttpOnly cookie.
func CreatePending2FA(p Pending2FA) string {
	token := utils.GenerateRandomString(32)
	if p.CreatedAt.IsZero() {
		p.CreatedAt = time.Now().UTC()
	}
	flowMu.Lock()
	pending2FACache.Set(token, p, Pending2FATTL)
	flowMu.Unlock()
	return token
}

// GetPending2FA returns the active pending OAuth 2FA challenge without consuming it.
func GetPending2FA(token string) (Pending2FA, bool) {
	if token == "" {
		return Pending2FA{}, false
	}
	flowMu.Lock()
	defer flowMu.Unlock()
	return pending2FACache.Get(token)
}

// DeletePending2FA removes a pending OAuth 2FA challenge.
func DeletePending2FA(token string) {
	if token == "" {
		return
	}
	flowMu.Lock()
	pending2FACache.Delete(token)
	flowMu.Unlock()
}

// ResetFlowCachesForTest clears in-memory binding and pending-2FA caches.
func ResetFlowCachesForTest() {
	flowMu.Lock()
	bindingStates.Flush()
	pending2FACache.Flush()
	flowMu.Unlock()
}
