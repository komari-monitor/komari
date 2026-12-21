package mcp

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/komari-monitor/komari/database/accounts"
	"github.com/komari-monitor/komari/database/auditlog"
	"github.com/komari-monitor/komari/pkg/rpc"
	"github.com/komari-monitor/komari/utils"
	"github.com/komari-monitor/komari/web/api"
	jsonRpc "github.com/komari-monitor/komari/web/rpc/jsonrpc"
)

const (
	oauthAuthCodeTTL          = 60 * time.Second
	oauthAccessTokenExpiresIn = 3600
	oauthMaxRegisterBodyBytes = 64 * 1024
	oauthMaxTokenBodyBytes    = 32 * 1024
	oauthRegisterRateLimit    = 20
	oauthRegisterRateWindow   = time.Minute
	oauthMaxRateBuckets       = 4096
	oauthMaxAuthCodes         = 4096
)

var defaultOAuthScopes = []string{
	rpc.ScopeNodesRead,
	rpc.ScopeTasksRead,
	rpc.ScopeNotificationsRead,
	rpc.ScopeSystemRead,
}

type oauthAuthCodeEntry struct {
	ClientID         string
	ClientName       string
	UserUUID         string
	RedirectURI      string
	CodeChallenge    string
	Resource         string
	Scopes           []string
	DataMasking      bool
	RefreshExpiresAt *time.Time
	NoRefreshExpiry  bool
	ExpiresAt        time.Time
}

type registerRateBucket struct {
	windowStart time.Time
	count       int
}

var (
	oauthCodeMu  sync.Mutex
	oauthCodes   = map[string]oauthAuthCodeEntry{}
	oauthRegMu   sync.Mutex
	oauthRegHits = map[string]*registerRateBucket{}
)

func resetOAuthInMemoryState() {
	oauthCodeMu.Lock()
	clear(oauthCodes)
	oauthCodeMu.Unlock()
	oauthRegMu.Lock()
	clear(oauthRegHits)
	oauthRegMu.Unlock()
	resetCIMDCache()
}

func mcpResourceURL(c *gin.Context) string {
	origin := jsonRpc.RequestOriginFromGin(c)
	if origin == "" {
		return ""
	}
	return origin + "/api/mcp"
}

func mcpWWWAuthenticateHeader(c *gin.Context) string {
	origin := jsonRpc.RequestOriginFromGin(c)
	if origin == "" {
		return `Bearer realm="komari-mcp"`
	}
	return fmt.Sprintf(`Bearer realm="komari-mcp", resource_metadata="%s/.well-known/oauth-protected-resource/api/mcp"`, origin)
}

func supportedScopeIDs() []string {
	defs := rpc.AllScopes()
	out := make([]string, 0, len(defs))
	for _, d := range defs {
		out = append(out, d.ID)
	}
	return out
}

func writeOAuthError(c *gin.Context, status int, code, description string) {
	c.JSON(status, gin.H{
		"error":             code,
		"error_description": description,
	})
}

func checkOAuthRegisterRateLimit(clientIP string) bool {
	ip := strings.TrimSpace(clientIP)
	if ip == "" {
		return true
	}
	now := time.Now().UTC()
	oauthRegMu.Lock()
	defer oauthRegMu.Unlock()

	cutoff := now.Add(-oauthRegisterRateWindow)
	for k, b := range oauthRegHits {
		if b.windowStart.Before(cutoff) {
			delete(oauthRegHits, k)
		}
	}
	if len(oauthRegHits) >= oauthMaxRateBuckets {
		clear(oauthRegHits)
	}

	b, ok := oauthRegHits[ip]
	if !ok || b.windowStart.Before(cutoff) {
		oauthRegHits[ip] = &registerRateBucket{windowStart: now, count: 1}
		return true
	}
	if b.count >= oauthRegisterRateLimit {
		return false
	}
	b.count++
	return true
}

func isValidPKCEChallenge(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_') {
			return false
		}
	}
	return true
}

func isValidPKCEVerifier(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '.' || ch == '_' || ch == '~') {
			return false
		}
	}
	return true
}

func verifyPKCES256(verifier, challenge string) bool {
	if !isValidPKCEVerifier(verifier) || !isValidPKCEChallenge(challenge) {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

func redirectURIAllowed(registered []string, candidate string) bool {
	for _, uri := range registered {
		if uri == candidate {
			return true
		}
	}
	return false
}

func validateAuthorizeParams(c *gin.Context, clientID, redirectURI, codeChallenge, method, resource, state string) (clientName string, resolvedResource string, errCode string, errDesc string) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return "", "", "invalid_request", "client_id is required"
	}
	client, err := resolveOAuthClient(c.Request.Context(), clientID)
	if err != nil {
		if isCIMDClientID(clientID) {
			return "", "", "invalid_client", "invalid client metadata document: " + err.Error()
		}
		return "", "", "invalid_client", "unknown client_id"
	}
	if redirectURI == "" || !redirectURIAllowed(client.RedirectURIs, redirectURI) {
		return "", "", "invalid_request", "redirect_uri is not registered for this client"
	}
	if !isValidPKCEChallenge(codeChallenge) {
		return "", "", "invalid_request", "code_challenge must be 43-128 base64url characters"
	}
	if method != "S256" {
		return "", "", "invalid_request", "code_challenge_method must be S256"
	}

	expectedResource := mcpResourceURL(c)
	if strings.TrimSpace(resource) != "" {
		if expectedResource == "" || !accounts.MCPOAuthResourceMatches(resource, expectedResource) {
			return "", "", "invalid_target", "resource does not match this MCP server"
		}
		resolvedResource = expectedResource
	} else {
		resolvedResource = expectedResource
	}
	if resolvedResource == "" {
		return "", "", "invalid_request", "unable to determine MCP server origin"
	}
	return client.ClientName, resolvedResource, "", ""
}

func buildOAuthRedirectURL(baseURI string, params map[string]string) (string, error) {
	u, err := url.Parse(baseURI)
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func storeOAuthAuthCode(entry oauthAuthCodeEntry) string {
	now := time.Now().UTC()
	entry.ExpiresAt = now.Add(oauthAuthCodeTTL)
	code := utils.GenerateRandomString(40)

	oauthCodeMu.Lock()
	for k, v := range oauthCodes {
		if !now.Before(v.ExpiresAt) {
			delete(oauthCodes, k)
		}
	}
	if len(oauthCodes) >= oauthMaxAuthCodes {
		clear(oauthCodes)
	}
	oauthCodes[code] = entry
	oauthCodeMu.Unlock()
	return code
}

func consumeOAuthAuthCode(code string) (oauthAuthCodeEntry, bool) {
	if code == "" {
		return oauthAuthCodeEntry{}, false
	}
	now := time.Now().UTC()
	oauthCodeMu.Lock()
	entry, ok := oauthCodes[code]
	if ok {
		delete(oauthCodes, code)
	}
	oauthCodeMu.Unlock()
	if !ok || !now.Before(entry.ExpiresAt) {
		return oauthAuthCodeEntry{}, false
	}
	return entry, true
}

func requireInteractiveUser(c *gin.Context) (*rpc.Principal, bool) {
	p := api.GetPrincipal(c)
	if p == nil {
		p = api.IdentifyPrincipal(c)
	}
	if p == nil || p.Type == rpc.PrincipalAnonymous || p.Type == rpc.PrincipalAgent {
		api.RespondError(c, http.StatusUnauthorized, "Authentication required.")
		return nil, false
	}
	if p.Type != rpc.PrincipalUser {
		api.RespondError(c, http.StatusForbidden, "This operation requires an interactive user session.")
		return nil, false
	}
	return p, true
}

func parseRequestedScopes(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return []string{}
	}
	seen := make(map[string]struct{})
	out := make([]string, 0)
	for _, field := range strings.Fields(raw) {
		if !rpc.IsValidScope(field) {
			continue
		}
		if _, ok := seen[field]; !ok {
			seen[field] = struct{}{}
			out = append(out, field)
		}
	}
	return out
}

func extractRedirectOrigin(rawURI string) string {
	u, err := url.Parse(rawURI)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme) + "://" + u.Host
}

func parseOAuthFormOrJSON(c *gin.Context) (map[string]string, error) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, oauthMaxTokenBodyBytes)
	body, err := io.ReadAll(c.Request.Body)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string)
	if len(body) == 0 {
		return out, nil
	}
	ct := strings.ToLower(c.GetHeader("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var raw map[string]any
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, err
		}
		for k, v := range raw {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
		return out, nil
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	for k, vals := range values {
		if len(vals) > 0 {
			out[k] = vals[0]
		}
	}
	return out, nil
}

// HandleProtectedResourceMetadata serves RFC 9728 OAuth 2.0 Protected Resource Metadata.
func HandleProtectedResourceMetadata(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !isMCPEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	origin := jsonRpc.RequestOriginFromGin(c)
	if origin == "" {
		writeOAuthError(c, http.StatusBadRequest, "invalid_request", "unable to determine server origin")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"resource":                 origin + "/api/mcp",
		"authorization_servers":    []string{origin},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         supportedScopeIDs(),
	})
}

// HandleAuthorizationServerMetadata serves RFC 8414 OAuth 2.0 Authorization Server Metadata.
func HandleAuthorizationServerMetadata(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !isMCPEnabled() {
		c.Status(http.StatusNotFound)
		return
	}
	origin := jsonRpc.RequestOriginFromGin(c)
	if origin == "" {
		writeOAuthError(c, http.StatusBadRequest, "invalid_request", "unable to determine server origin")
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"issuer":                                     origin,
		"authorization_endpoint":                     origin + "/api/mcp/oauth/authorize",
		"token_endpoint":                             origin + "/api/mcp/oauth/token",
		"registration_endpoint":                      origin + "/api/mcp/oauth/register",
		"revocation_endpoint":                        origin + "/api/mcp/oauth/revoke",
		"response_types_supported":                   []string{"code"},
		"grant_types_supported":                      []string{"authorization_code", "refresh_token"},
		"token_endpoint_auth_methods_supported":      []string{"none", "client_secret_post", "client_secret_basic"},
		"revocation_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"code_challenge_methods_supported":           []string{"S256"},
		"client_id_metadata_document_supported":      true,
		"scopes_supported":                           supportedScopeIDs(),
	})
}

// HandleOAuthRegister implements RFC 7591 Dynamic Client Registration.
func HandleOAuthRegister(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !isMCPEnabled() {
		writeOAuthError(c, http.StatusForbidden, "access_denied", "MCP endpoint is disabled in server settings")
		return
	}
	if !checkOAuthRegisterRateLimit(c.ClientIP()) {
		writeOAuthError(c, http.StatusTooManyRequests, "temporarily_unavailable", "too many client registration requests")
		return
	}

	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, oauthMaxRegisterBodyBytes)
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		writeOAuthError(c, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}

	client, clientSecret, err := accounts.CreateMCPOAuthClientWithAuth(req.ClientName, req.RedirectURIs, req.TokenEndpointAuthMethod)
	if err != nil {
		errCode := "invalid_redirect_uri"
		if errors.Is(err, accounts.ErrMCPOAuthAuthMethod) {
			errCode = "invalid_client_metadata"
		}
		writeOAuthError(c, http.StatusBadRequest, errCode, err.Error())
		return
	}

	resp := gin.H{
		"client_id":                  client.ClientID,
		"client_id_issued_at":        client.CreatedAt.Unix(),
		"client_name":                client.ClientName,
		"redirect_uris":              []string(client.RedirectURIs),
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": client.TokenEndpointAuthMethod,
	}
	if clientSecret != "" {
		resp["client_secret"] = clientSecret
		resp["client_secret_expires_at"] = 0
	}
	c.JSON(http.StatusCreated, resp)
}

// HandleOAuthAuthorize validates the OAuth 2.1 authorization request and redirects to the consent UI.
func HandleOAuthAuthorize(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !isMCPEnabled() {
		writeOAuthError(c, http.StatusForbidden, "access_denied", "MCP endpoint is disabled in server settings")
		return
	}

	if c.Query("response_type") != "code" {
		writeOAuthError(c, http.StatusBadRequest, "unsupported_response_type", "response_type must be code")
		return
	}
	_, _, errCode, errDesc := validateAuthorizeParams(
		c,
		c.Query("client_id"),
		c.Query("redirect_uri"),
		c.Query("code_challenge"),
		c.Query("code_challenge_method"),
		c.Query("resource"),
		c.Query("state"),
	)
	if errCode != "" {
		writeOAuthError(c, http.StatusBadRequest, errCode, errDesc)
		return
	}

	target := "/mcp/authorize"
	if rawQuery := c.Request.URL.RawQuery; rawQuery != "" {
		target += "?" + rawQuery
	}
	c.Redirect(http.StatusFound, target)
}

// HandleOAuthAuthorizeInfo returns metadata needed to render the MCP OAuth consent screen.
func HandleOAuthAuthorizeInfo(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	if !isMCPEnabled() {
		api.RespondError(c, http.StatusForbidden, "MCP endpoint is disabled in server settings")
		return
	}
	if _, ok := requireInteractiveUser(c); !ok {
		return
	}

	if c.Query("response_type") != "code" {
		api.RespondError(c, http.StatusBadRequest, "response_type must be code")
		return
	}
	clientID := strings.TrimSpace(c.Query("client_id"))
	redirectURI := c.Query("redirect_uri")
	clientName, resolvedResource, errCode, errDesc := validateAuthorizeParams(
		c,
		clientID,
		redirectURI,
		c.Query("code_challenge"),
		c.Query("code_challenge_method"),
		c.Query("resource"),
		c.Query("state"),
	)
	if errCode != "" {
		api.RespondError(c, http.StatusBadRequest, errDesc)
		return
	}

	requestedScopes := parseRequestedScopes(c.Query("scope"))
	defaults := append([]string(nil), defaultOAuthScopes...)
	api.RespondSuccess(c, gin.H{
		"client_id":        clientID,
		"client_name":      clientName,
		"redirect_uri":     redirectURI,
		"redirect_origin":  extractRedirectOrigin(redirectURI),
		"requested_scopes": requestedScopes,
		"default_scopes":   defaults,
		"resource":         resolvedResource,
		"state":            c.Query("state"),
		"scopes":           rpc.AllScopes(),
	})
}

// HandleOAuthDecision records the user's approve/deny consent decision and returns the redirect target.
func HandleOAuthDecision(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("X-Frame-Options", "DENY")
	c.Header("Content-Security-Policy", "frame-ancestors 'none'")
	if !isMCPEnabled() {
		api.RespondError(c, http.StatusForbidden, "MCP endpoint is disabled in server settings")
		return
	}
	p, ok := requireInteractiveUser(c)
	if !ok {
		return
	}

	var req struct {
		Approved            bool     `json:"approved"`
		ClientID            string   `json:"client_id"`
		RedirectURI         string   `json:"redirect_uri"`
		CodeChallenge       string   `json:"code_challenge"`
		CodeChallengeMethod string   `json:"code_challenge_method"`
		State               string   `json:"state"`
		Resource            string   `json:"resource"`
		Scopes              []string `json:"scopes"`
		DataMasking         *bool    `json:"data_masking"`
		ExpiresInDays       *int     `json:"expires_in_days"`
		TwoFa               string   `json:"2fa_code"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid request body: "+err.Error())
		return
	}

	clientID := strings.TrimSpace(req.ClientID)
	clientName, resolvedResource, errCode, errDesc := validateAuthorizeParams(
		c,
		clientID,
		req.RedirectURI,
		req.CodeChallenge,
		req.CodeChallengeMethod,
		req.Resource,
		req.State,
	)
	if errCode != "" {
		api.RespondError(c, http.StatusBadRequest, errDesc)
		return
	}

	if !req.Approved {
		target, err := buildOAuthRedirectURL(req.RedirectURI, map[string]string{
			"error": "access_denied",
			"state": req.State,
		})
		if err != nil {
			api.RespondError(c, http.StatusBadRequest, "Invalid redirect_uri")
			return
		}
		api.RespondSuccess(c, gin.H{"redirect_to": target})
		return
	}

	scopes, err := rpc.NormalizeScopes(req.Scopes)
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, err.Error())
		return
	}

	if c.GetString("uuid") == "" {
		c.Set("uuid", p.UserUUID)
	}
	if req.TwoFa != "" {
		c.Set("2fa_code", req.TwoFa)
	}
	if _, err := api.VerifySensitive2FAWithOpts(c, api.Sensitive2FAOptions{AllowStepUp: true}); err != nil {
		api.RespondSensitive2FAError(c, err)
		return
	}

	dataMasking := true
	if req.DataMasking != nil {
		dataMasking = *req.DataMasking
	}

	var (
		refreshExpiresAt *time.Time
		noRefreshExpiry  bool
	)
	if req.ExpiresInDays != nil {
		if *req.ExpiresInDays <= 0 {
			noRefreshExpiry = true
		} else {
			exp := time.Now().UTC().Add(time.Duration(*req.ExpiresInDays) * 24 * time.Hour)
			refreshExpiresAt = &exp
		}
	}

	code := storeOAuthAuthCode(oauthAuthCodeEntry{
		ClientID:         clientID,
		ClientName:       clientName,
		UserUUID:         p.UserUUID,
		RedirectURI:      req.RedirectURI,
		CodeChallenge:    req.CodeChallenge,
		Resource:         resolvedResource,
		Scopes:           scopes,
		DataMasking:      dataMasking,
		RefreshExpiresAt: refreshExpiresAt,
		NoRefreshExpiry:  noRefreshExpiry,
	})

	target, err := buildOAuthRedirectURL(req.RedirectURI, map[string]string{
		"code":  code,
		"state": req.State,
	})
	if err != nil {
		api.RespondError(c, http.StatusBadRequest, "Invalid redirect_uri")
		return
	}

	auditlog.Log(
		c.ClientIP(),
		p.UserUUID,
		fmt.Sprintf("Authorize MCP OAuth client: client_id=%s, client=%q, scopes=%v, data_masking=%t", clientID, clientName, scopes, dataMasking),
		"warn",
	)
	api.RespondSuccess(c, gin.H{"redirect_to": target})
}

func extractOAuthClientCredentials(c *gin.Context, params map[string]string) (clientID, clientSecret string, usedBasic bool, ok bool) {
	authHeader := strings.TrimSpace(c.GetHeader("Authorization"))
	if len(authHeader) >= 6 && strings.EqualFold(authHeader[:6], "Basic ") {
		usedBasic = true
		encoded := strings.TrimSpace(authHeader[6:])
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return "", "", true, false
		}
		sep := strings.IndexByte(string(decoded), ':')
		if sep < 0 {
			return "", "", true, false
		}
		rawID := string(decoded[:sep])
		rawSecret := string(decoded[sep+1:])
		if unescapedID, err := url.QueryUnescape(rawID); err == nil {
			clientID = unescapedID
		} else {
			clientID = rawID
		}
		if unescapedSecret, err := url.QueryUnescape(rawSecret); err == nil {
			clientSecret = unescapedSecret
		} else {
			clientSecret = rawSecret
		}
		return strings.TrimSpace(clientID), clientSecret, true, true
	}
	return strings.TrimSpace(params["client_id"]), params["client_secret"], false, true
}

func writeInvalidClientError(c *gin.Context, usedBasic bool) {
	if usedBasic {
		c.Header("WWW-Authenticate", `Basic realm="komari-mcp"`)
	}
	writeOAuthError(c, http.StatusUnauthorized, "invalid_client", "invalid client credentials")
}

// HandleOAuthToken exchanges authorization codes or refresh tokens for OAuth 2.1 tokens.
func HandleOAuthToken(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	if !isMCPEnabled() {
		writeOAuthError(c, http.StatusForbidden, "access_denied", "MCP endpoint is disabled in server settings")
		return
	}

	params, err := parseOAuthFormOrJSON(c)
	if err != nil {
		writeOAuthError(c, http.StatusBadRequest, "invalid_request", "failed to parse token request body")
		return
	}

	clientID, clientSecret, usedBasic, credOK := extractOAuthClientCredentials(c, params)
	if !credOK {
		writeInvalidClientError(c, usedBasic)
		return
	}

	grantType := strings.TrimSpace(params["grant_type"])
	switch grantType {
	case "authorization_code":
		code := strings.TrimSpace(params["code"])
		redirectURI := params["redirect_uri"]
		codeVerifier := params["code_verifier"]
		resource := strings.TrimSpace(params["resource"])

		if clientID != "" && !isCIMDClientID(clientID) {
			if client, err := accounts.GetMCPOAuthClient(clientID); err == nil && client.ClientSecretHash != "" {
				if !accounts.VerifyMCPOAuthClientSecret(client, clientSecret) {
					writeInvalidClientError(c, usedBasic)
					return
				}
			}
		}

		entry, ok := consumeOAuthAuthCode(code)
		if !ok {
			writeOAuthError(c, http.StatusBadRequest, "invalid_grant", "invalid or expired authorization code")
			return
		}
		if clientID != entry.ClientID || redirectURI != entry.RedirectURI {
			writeOAuthError(c, http.StatusBadRequest, "invalid_grant", "client_id or redirect_uri mismatch")
			return
		}
		if resource != "" && !accounts.MCPOAuthResourceMatches(resource, entry.Resource) {
			writeOAuthError(c, http.StatusBadRequest, "invalid_target", "resource mismatch")
			return
		}
		if !verifyPKCES256(codeVerifier, entry.CodeChallenge) {
			writeOAuthError(c, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
			return
		}

		grant, accessToken, refreshToken, err := accounts.CreateMCPOAuthGrant(accounts.CreateMCPOAuthGrantInput{
			ClientID:         entry.ClientID,
			ClientName:       entry.ClientName,
			UserUUID:         entry.UserUUID,
			Resource:         entry.Resource,
			Scopes:           entry.Scopes,
			DataMasking:      &entry.DataMasking,
			AccessTTL:        time.Duration(oauthAccessTokenExpiresIn) * time.Second,
			RefreshExpiresAt: entry.RefreshExpiresAt,
			NoRefreshExpiry:  entry.NoRefreshExpiry,
		})
		if err != nil {
			writeOAuthError(c, http.StatusBadRequest, "invalid_grant", err.Error())
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"access_token":  accessToken,
			"token_type":    "Bearer",
			"expires_in":    oauthAccessTokenExpiresIn,
			"refresh_token": refreshToken,
			"scope":         strings.Join([]string(grant.Scopes), " "),
		})

	case "refresh_token":
		refreshToken := strings.TrimSpace(params["refresh_token"])
		resource := strings.TrimSpace(params["resource"])

		if clientID != "" && !isCIMDClientID(clientID) {
			if client, err := accounts.GetMCPOAuthClient(clientID); err == nil && client.ClientSecretHash != "" {
				if !accounts.VerifyMCPOAuthClientSecret(client, clientSecret) {
					writeInvalidClientError(c, usedBasic)
					return
				}
			}
		} else if clientID == "" && refreshToken != "" {
			if client, err := accounts.GetMCPOAuthClientByRefreshToken(refreshToken); err == nil && client.ClientSecretHash != "" {
				writeInvalidClientError(c, usedBasic)
				return
			}
		}

		expectedResource := mcpResourceURL(c)
		if resource != "" {
			if expectedResource != "" && !accounts.MCPOAuthResourceMatches(resource, expectedResource) {
				writeOAuthError(c, http.StatusBadRequest, "invalid_target", "resource mismatch")
				return
			}
			expectedResource = resource
		}

		grant, newAccess, newRefresh, err := accounts.RefreshMCPOAuthGrant(refreshToken, clientID, expectedResource, c.ClientIP())
		if err != nil {
			if errors.Is(err, accounts.ErrMCPOAuthInvalidGrant) {
				writeOAuthError(c, http.StatusBadRequest, "invalid_grant", err.Error())
				return
			}
			writeOAuthError(c, http.StatusInternalServerError, "server_error", "failed to refresh token")
			return
		}

		c.JSON(http.StatusOK, gin.H{
			"access_token":  newAccess,
			"token_type":    "Bearer",
			"expires_in":    oauthAccessTokenExpiresIn,
			"refresh_token": newRefresh,
			"scope":         strings.Join([]string(grant.Scopes), " "),
		})

	default:
		writeOAuthError(c, http.StatusBadRequest, "unsupported_grant_type", "supported grant types are authorization_code and refresh_token")
	}
}

// HandleOAuthRevoke implements RFC 7009 token revocation.
func HandleOAuthRevoke(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	if !isMCPEnabled() {
		writeOAuthError(c, http.StatusForbidden, "access_denied", "MCP endpoint is disabled in server settings")
		return
	}

	params, err := parseOAuthFormOrJSON(c)
	if err != nil {
		writeOAuthError(c, http.StatusBadRequest, "invalid_request", "failed to parse revocation request body")
		return
	}
	if err := accounts.RevokeMCPOAuthToken(params["token"]); err != nil {
		writeOAuthError(c, http.StatusInternalServerError, "server_error", "failed to revoke token")
		return
	}
	c.Status(http.StatusOK)
}
