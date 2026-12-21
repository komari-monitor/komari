package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/komari-monitor/komari/database/accounts"
)

const (
	cimdCacheTTL      = 10 * time.Minute
	cimdCacheMaxSize  = 256
	cimdHTTPTimeout   = 5 * time.Second
	cimdMaxBodyBytes  = 64 * 1024
	cimdMaxRedirects  = 3
)

type resolvedOAuthClient struct {
	ClientID                string
	ClientName              string
	RedirectURIs            []string
	TokenEndpointAuthMethod string
	ClientSecretHash        string
	IsCIMD                  bool
}

type cimdDocument struct {
	ClientID                string   `json:"client_id"`
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

type cimdCacheEntry struct {
	client    *resolvedOAuthClient
	expiresAt time.Time
}

var (
	cimdCacheMu sync.Mutex
	cimdCache   = map[string]cimdCacheEntry{}

	// cimdFetchFunc is a package-level hook replaceable in unit tests.
	cimdFetchFunc = defaultFetchCIMD

	// cimdLookupIPAddr is a package-level hook replaceable in unit tests.
	cimdLookupIPAddr = func(ctx context.Context, host string) ([]net.IPAddr, error) {
		return net.DefaultResolver.LookupIPAddr(ctx, host)
	}
)

func resetCIMDCache() {
	cimdCacheMu.Lock()
	clear(cimdCache)
	cimdCacheMu.Unlock()
}

func isCIMDClientID(clientID string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(clientID)), "https://")
}

func validateCIMDURL(raw string) (*url.URL, error) {
	if !strings.HasPrefix(raw, "https://") {
		return nil, errors.New("CIMD client_id must use https:// scheme")
	}
	if strings.Contains(raw, "#") {
		return nil, errors.New("CIMD client_id must not contain a fragment")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid CIMD client_id URL: %w", err)
	}
	if u.Scheme != "https" {
		return nil, errors.New("CIMD client_id must use https scheme")
	}
	if u.User != nil {
		return nil, errors.New("CIMD client_id must not contain userinfo")
	}
	if u.Fragment != "" {
		return nil, errors.New("CIMD client_id must not contain a fragment")
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return nil, errors.New("CIMD client_id must include a host")
	}
	if net.ParseIP(host) != nil {
		return nil, errors.New("CIMD client_id host must not be an IP literal")
	}
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".home.arpa") {
		return nil, errors.New("CIMD client_id host is not allowed")
	}
	if u.Path == "" || u.Path == "/" {
		return nil, errors.New("CIMD client_id must have a non-root path")
	}
	for _, pathCandidate := range []string{u.Path, u.RawPath} {
		for _, seg := range strings.Split(pathCandidate, "/") {
			if seg == ".." {
				return nil, errors.New("CIMD client_id path must not contain '..' segments")
			}
		}
	}
	return u, nil
}

func isSafePublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	return !ip.IsPrivate() &&
		!ip.IsLoopback() &&
		!ip.IsLinkLocalUnicast() &&
		!ip.IsLinkLocalMulticast() &&
		!ip.IsUnspecified() &&
		!ip.IsMulticast()
}

func safeCIMDDialContext(dialer *net.Dialer) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		ips, err := cimdLookupIPAddr(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve CIMD host: %w", err)
		}
		if len(ips) == 0 {
			return nil, errors.New("CIMD host resolved to no IP addresses")
		}
		for _, ipAddr := range ips {
			if !isSafePublicIP(ipAddr.IP) {
				return nil, fmt.Errorf("CIMD host resolved to disallowed IP %s", ipAddr.IP.String())
			}
		}
		var lastErr error
		for _, ipAddr := range ips {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func newDefaultCIMDHTTPClient() *http.Client {
	dialer := &net.Dialer{
		Timeout:   cimdHTTPTimeout,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:               nil,
		DialContext:         safeCIMDDialContext(dialer),
		TLSHandshakeTimeout: cimdHTTPTimeout,
		MaxIdleConns:        16,
		IdleConnTimeout:     30 * time.Second,
	}
	return &http.Client{
		Timeout:   cimdHTTPTimeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= cimdMaxRedirects {
				return errors.New("too many redirects fetching CIMD document")
			}
			if _, err := validateCIMDURL(req.URL.String()); err != nil {
				return fmt.Errorf("disallowed CIMD redirect target: %w", err)
			}
			return nil
		},
	}
}

func defaultFetchCIMD(ctx context.Context, clientID string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientID, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	client := newDefaultCIMDHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CIMD endpoint returned status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, cimdMaxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > cimdMaxBodyBytes {
		return nil, errors.New("CIMD document exceeds maximum allowed size")
	}
	return body, nil
}

func parseAndValidateCIMDDocument(clientID string, u *url.URL, body []byte) (*resolvedOAuthClient, error) {
	var doc cimdDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("invalid CIMD JSON document: %w", err)
	}
	if doc.ClientID != clientID {
		return nil, errors.New("CIMD document client_id does not match request client_id")
	}
	validatedURIs, err := accounts.ValidateMCPOAuthRedirectURIs(doc.RedirectURIs)
	if err != nil {
		return nil, fmt.Errorf("invalid CIMD redirect_uris: %w", err)
	}
	authMethod := strings.TrimSpace(doc.TokenEndpointAuthMethod)
	if authMethod != "" && authMethod != "none" {
		return nil, errors.New("CIMD client must use token_endpoint_auth_method 'none'")
	}
	clientName := strings.TrimSpace(doc.ClientName)
	if clientName == "" {
		clientName = u.Hostname()
	}
	if clientName == "" {
		clientName = "MCP Client"
	}
	return &resolvedOAuthClient{
		ClientID:                clientID,
		ClientName:              clientName,
		RedirectURIs:            validatedURIs,
		TokenEndpointAuthMethod: "none",
		IsCIMD:                  true,
	}, nil
}

func getCachedCIMDClient(clientID string, now time.Time) (*resolvedOAuthClient, bool) {
	cimdCacheMu.Lock()
	defer cimdCacheMu.Unlock()
	entry, ok := cimdCache[clientID]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.expiresAt) {
		delete(cimdCache, clientID)
		return nil, false
	}
	return entry.client, true
}

func putCachedCIMDClient(clientID string, client *resolvedOAuthClient, now time.Time) {
	cimdCacheMu.Lock()
	defer cimdCacheMu.Unlock()
	for k, v := range cimdCache {
		if !now.Before(v.expiresAt) {
			delete(cimdCache, k)
		}
	}
	if len(cimdCache) >= cimdCacheMaxSize {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range cimdCache {
			if oldestKey == "" || v.expiresAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.expiresAt
			}
		}
		if oldestKey != "" {
			delete(cimdCache, oldestKey)
		}
	}
	cimdCache[clientID] = cimdCacheEntry{
		client:    client,
		expiresAt: now.Add(cimdCacheTTL),
	}
}

func resolveCIMDClient(ctx context.Context, clientID string) (*resolvedOAuthClient, error) {
	u, err := validateCIMDURL(clientID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if cached, ok := getCachedCIMDClient(clientID, now); ok {
		return cached, nil
	}
	body, err := cimdFetchFunc(ctx, clientID)
	if err != nil {
		return nil, err
	}
	client, err := parseAndValidateCIMDDocument(clientID, u, body)
	if err != nil {
		return nil, err
	}
	putCachedCIMDClient(clientID, client, now)
	return client, nil
}

func resolveOAuthClient(ctx context.Context, clientID string) (*resolvedOAuthClient, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, accounts.ErrMCPOAuthClientNotFound
	}
	if isCIMDClientID(clientID) {
		return resolveCIMDClient(ctx, clientID)
	}
	client, err := accounts.GetMCPOAuthClient(clientID)
	if err != nil {
		return nil, err
	}
	authMethod := client.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = "none"
	}
	return &resolvedOAuthClient{
		ClientID:                client.ClientID,
		ClientName:              client.ClientName,
		RedirectURIs:            []string(client.RedirectURIs),
		TokenEndpointAuthMethod: authMethod,
		ClientSecretHash:        client.ClientSecretHash,
		IsCIMD:                  false,
	}, nil
}
