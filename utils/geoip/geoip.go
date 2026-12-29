package geoip

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/komari-monitor/komari/internal/config"
	"github.com/komari-monitor/komari/internal/ttlcache"
	logger "github.com/komari-monitor/komari/utils/log"
)

type GeoInfo struct {
	ISOCode string
	Name    string
}

type provider interface {
	Name() string
	GetGeoInfo(ip net.IP) (*GeoInfo, error)
	UpdateDatabase() error
	Close() error
}

var (
	providerMu      sync.RWMutex
	currentProvider provider
	geoCache        = ttlcache.New[string, *GeoInfo](48 * time.Hour)
	httpClient      = &http.Client{Timeout: 5 * time.Second}
)

type httpProvider struct {
	name    string
	url     func(ip string) string
	headers func(req *http.Request)
	parse   func(ip string, status int, dec *json.Decoder) (*GeoInfo, error)
}

func (p *httpProvider) Name() string          { return p.name }
func (p *httpProvider) UpdateDatabase() error { return nil }
func (p *httpProvider) Close() error          { return nil }

func (p *httpProvider) GetGeoInfo(ip net.IP) (*GeoInfo, error) {
	ipStr := ip.String()
	req, err := http.NewRequest(http.MethodGet, p.url(ipStr), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build %s request: %w", p.name, err)
	}
	if p.headers != nil {
		p.headers(req)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get geo info from %s: %w", p.name, err)
	}
	defer resp.Body.Close()
	return p.parse(ipStr, resp.StatusCode, json.NewDecoder(resp.Body))
}

var (
	internetDataBaseURL = "https://api.internetdata.io"
	ip2locationAPIURL   = "https://api.ip2location.io/"
	ipwhoOrgBaseURL     = "https://api.ipwho.org"
)

var httpProviders = map[string]*httpProvider{
	"geojs": {
		name: "geojs.io",
		url:  func(ip string) string { return "https://get.geojs.io/v1/ip/geo/" + ip + ".json" },
		parse: func(ip string, status int, dec *json.Decoder) (*GeoInfo, error) {
			if status != http.StatusOK {
				return nil, fmt.Errorf("geojs.io returned non-200 status: %d", status)
			}
			var r struct {
				Country     string `json:"country"`
				CountryCode string `json:"country_code"`
			}
			if err := dec.Decode(&r); err != nil {
				return nil, fmt.Errorf("failed to decode geojs.io response: %w", err)
			}
			if r.CountryCode == "" {
				return nil, fmt.Errorf("geojs.io returned empty geo info for ip: %s", ip)
			}
			return &GeoInfo{ISOCode: r.CountryCode, Name: r.Country}, nil
		},
	},
	"ip-api": {
		name: "ip-api.com",
		url: func(ip string) string {
			return "http://ip-api.com/json/" + ip + "?fields=status,message,country,countryCode"
		},
		parse: func(_ string, status int, dec *json.Decoder) (*GeoInfo, error) {
			if status != http.StatusOK {
				return nil, fmt.Errorf("ip-api.com returned non-200 status: %d", status)
			}
			var r struct {
				Status      string `json:"status"`
				Message     string `json:"message"`
				Country     string `json:"country"`
				CountryCode string `json:"countryCode"`
			}
			if err := dec.Decode(&r); err != nil {
				return nil, fmt.Errorf("failed to decode ip-api.com response: %w", err)
			}
			if r.Status != "success" {
				return nil, fmt.Errorf("ip-api.com returned an error: %s", r.Message)
			}
			return &GeoInfo{ISOCode: r.CountryCode, Name: r.Country}, nil
		},
	},
	"ipinfo": {
		name: "ipinfo.io",
		url:  func(ip string) string { return "https://ipinfo.io/" + ip + "/json" },
		parse: func(_ string, status int, dec *json.Decoder) (*GeoInfo, error) {
			if status != http.StatusOK {
				return nil, fmt.Errorf("ipinfo.io returned non-200 status: %d", status)
			}
			var r struct {
				Country string `json:"country"`
			}
			if err := dec.Decode(&r); err != nil {
				return nil, fmt.Errorf("failed to decode ipinfo.io response: %w", err)
			}
			return &GeoInfo{ISOCode: r.Country, Name: r.Country}, nil
		},
	},
	"internetdata": {
		name: "internetdata.io",
		url:  func(ip string) string { return strings.TrimRight(internetDataBaseURL, "/") + "/" + ip },
		parse: func(ip string, status int, dec *json.Decoder) (*GeoInfo, error) {
			if status != http.StatusOK {
				return nil, fmt.Errorf("internetdata.io returned non-200 status code: %d", status)
			}
			var r struct {
				Location struct {
					Country     string `json:"country"`
					CountryName string `json:"country_name"`
				} `json:"location"`
			}
			if err := dec.Decode(&r); err != nil {
				return nil, fmt.Errorf("failed to decode internetdata.io response: %w", err)
			}
			if r.Location.Country == "" {
				return nil, fmt.Errorf("internetdata.io returned empty geo info for ip: %s", ip)
			}
			return &GeoInfo{ISOCode: r.Location.Country, Name: r.Location.CountryName}, nil
		},
	},
	"ip2location": {
		name: "ip2location.io",
		url:  func(ip string) string { return ip2locationAPIURL + "?ip=" + url.QueryEscape(ip) },
		headers: func(req *http.Request) {
			if key := strings.TrimSpace(os.Getenv("KOMARI_IP2LOCATION_API_KEY")); key != "" {
				req.Header.Set("Authorization", "Bearer "+key)
			}
		},
		parse: func(ip string, status int, dec *json.Decoder) (*GeoInfo, error) {
			var r struct {
				CountryCode *string `json:"country_code"`
				CountryName *string `json:"country_name"`
				Error       *struct {
					Code    int    `json:"error_code"`
					Message string `json:"error_message"`
				} `json:"error"`
			}
			if err := dec.Decode(&r); err != nil {
				return nil, fmt.Errorf("failed to decode ip2location.io response (status %d): %w", status, err)
			}
			if r.Error != nil {
				return nil, fmt.Errorf("ip2location.io returned an error: %d %s", r.Error.Code, r.Error.Message)
			}
			if status != http.StatusOK {
				return nil, fmt.Errorf("ip2location.io returned non-200 status: %d", status)
			}
			if r.CountryCode == nil || len(*r.CountryCode) != 2 {
				return nil, fmt.Errorf("ip2location.io has no country for %s", ip)
			}
			name := *r.CountryCode
			if r.CountryName != nil && *r.CountryName != "" {
				name = *r.CountryName
			}
			return &GeoInfo{ISOCode: *r.CountryCode, Name: name}, nil
		},
	},
	"ipwhoorg": {
		name: "ipwho.org",
		url:  func(ip string) string { return ipwhoOrgBaseURL + "/ip/" + ip },
		headers: func(req *http.Request) {
			if key := strings.TrimSpace(os.Getenv("KOMARI_IPWHOORG_API_KEY")); key != "" {
				req.Header.Set("X-API-Key", key)
			}
		},
		parse: func(ip string, status int, dec *json.Decoder) (*GeoInfo, error) {
			var r struct {
				Success bool   `json:"success"`
				Message string `json:"message"`
				Error   string `json:"error"`
				Data    struct {
					GeoLocation struct {
						Country     string `json:"country"`
						CountryCode string `json:"countryCode"`
					} `json:"geoLocation"`
				} `json:"data"`
			}
			if err := dec.Decode(&r); err != nil {
				return nil, fmt.Errorf("failed to decode ipwho.org response (status %d): %w", status, err)
			}
			if r.Error == "missing_api_key" {
				return nil, fmt.Errorf("ipwho.org requires an API key: set the KOMARI_IPWHOORG_API_KEY environment variable")
			}
			if status != http.StatusOK || !r.Success {
				return nil, fmt.Errorf("ipwho.org returned an error (status %d): %s%s", status, r.Error, r.Message)
			}
			geo := r.Data.GeoLocation
			if len(geo.CountryCode) != 2 {
				return nil, fmt.Errorf("ipwho.org has no country for %s", ip)
			}
			name := geo.Country
			if name == "" {
				name = geo.CountryCode
			}
			return &GeoInfo{ISOCode: geo.CountryCode, Name: name}, nil
		},
	},
}

func GetRegionUnicodeEmoji(isoCode string) string {
	if len(isoCode) != 2 {
		return ""
	}
	isoCode = strings.ToUpper(isoCode)
	if !unicode.IsLetter(rune(isoCode[0])) || !unicode.IsLetter(rune(isoCode[1])) {
		return ""
	}
	return string([]rune{0x1F1E6 + rune(isoCode[0]-'A'), 0x1F1E6 + rune(isoCode[1]-'A')})
}

func InitGeoIp() {
	conf, err := config.GetMany(map[string]any{
		config.GeoIpEnabledKey:  true,
		config.GeoIpProviderKey: "ipinfo",
	})
	if err != nil {
		panic("Failed to get configuration for GeoIP: " + err.Error())
	}
	if !conf[config.GeoIpEnabledKey].(bool) {
		return
	}

	var next provider
	name, _ := conf[config.GeoIpProviderKey].(string)
	if name == "mmdb" {
		if svc, err := newMaxMindService(); err != nil {
			logger.Error("geoip", "failed to initialize MaxMind GeoIP service", "error", err)
		} else {
			next = svc
		}
	} else if hp, ok := httpProviders[name]; ok {
		next = hp
		logger.Info("geoip", "using GeoIP provider", "provider", hp.name)
	}

	providerMu.Lock()
	old := currentProvider
	currentProvider = next
	providerMu.Unlock()
	if old != nil && old != next {
		_ = old.Close()
	}
}

func Shutdown() error {
	providerMu.Lock()
	p := currentProvider
	currentProvider = nil
	providerMu.Unlock()
	if p == nil {
		return nil
	}
	return p.Close()
}

func GetGeoInfo(ip net.IP) (*GeoInfo, error) {
	providerMu.RLock()
	p := currentProvider
	providerMu.RUnlock()
	if p == nil {
		return nil, fmt.Errorf("you are using an empty GeoIP provider, please set a valid provider")
	}
	cacheKey := p.Name() + ":" + ip.String()
	if cached, found := geoCache.Get(cacheKey); found {
		return cached, nil
	}
	info, err := p.GetGeoInfo(ip)
	if err == nil && info != nil {
		geoCache.Set(cacheKey, info, ttlcache.DefaultExpiration)
	}
	return info, err
}

func UpdateDatabase() error {
	providerMu.RLock()
	p := currentProvider
	providerMu.RUnlock()
	if p == nil {
		return fmt.Errorf("you are using an empty GeoIP provider, please set a valid provider")
	}
	err := p.UpdateDatabase()
	if err == nil {
		geoCache.Flush()
		logger.Info("geoip", "cache cleared due to database update")
	}
	return err
}
