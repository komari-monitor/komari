package geoip

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// ip2locationAPIURL 是 IP2Location.io 的查询地址，测试时可替换。
var ip2locationAPIURL = "https://api.ip2location.io/"

// IP2LocationService 使用 IP2Location.io 服务实现 GeoIPService 接口。
type IP2LocationService struct {
	Client *http.Client
	// APIKey 可选。不填时每天最多 1000 次查询，按出口 IP 计算；
	// 在 https://www.ip2location.io 注册免费账号后每月 50000 次。
	// 通过环境变量 KOMARI_IP2LOCATION_API_KEY 设置。
	APIKey string
}

// ip2locationResponse 只包含免费额度可用且需要的字段。
type ip2locationResponse struct {
	CountryCode *string `json:"country_code"`
	CountryName *string `json:"country_name"`
	Error       *struct {
		Code    int    `json:"error_code"`
		Message string `json:"error_message"`
	} `json:"error"`
}

// NewIP2LocationService 创建并返回一个 IP2LocationService 的新实例。
func NewIP2LocationService() (*IP2LocationService, error) {
	return &IP2LocationService{
		Client: &http.Client{
			Timeout: 5 * time.Second,
		},
		APIKey: strings.TrimSpace(os.Getenv("KOMARI_IP2LOCATION_API_KEY")),
	}, nil
}

// Name 返回服务的名称。
func (s *IP2LocationService) Name() string {
	return "ip2location.io"
}

// GetGeoInfo 使用 IP2Location.io 服务检索给定 IP 地址的国家信息。
func (s *IP2LocationService) GetGeoInfo(ip net.IP) (*GeoInfo, error) {
	apiURL := ip2locationAPIURL + "?ip=" + url.QueryEscape(ip.String())

	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to build ip2location.io request: %w", err)
	}
	if s.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+s.APIKey)
	}

	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to get geo info from ip2location.io: %w", err)
	}
	defer resp.Body.Close()

	var apiResp ip2locationResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return nil, fmt.Errorf("failed to decode ip2location.io response (status %d): %w", resp.StatusCode, err)
	}

	if apiResp.Error != nil {
		return nil, fmt.Errorf("ip2location.io returned an error: %d %s", apiResp.Error.Code, apiResp.Error.Message)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ip2location.io returned non-200 status: %d %s", resp.StatusCode, resp.Status)
	}

	// 私有地址或保留地址的 country_code 为 null 或 "-"
	if apiResp.CountryCode == nil || len(*apiResp.CountryCode) != 2 {
		return nil, fmt.Errorf("ip2location.io has no country for %s", ip.String())
	}

	name := *apiResp.CountryCode
	if apiResp.CountryName != nil && *apiResp.CountryName != "" {
		name = *apiResp.CountryName
	}

	return &GeoInfo{
		ISOCode: *apiResp.CountryCode,
		Name:    name,
	}, nil
}

// UpdateDatabase 对于 IP2Location.io 是一个空操作，因为它是一个 Web 服务。
func (s *IP2LocationService) UpdateDatabase() error {
	return nil
}

// Close 对于 IP2Location.io 是一个空操作。
func (s *IP2LocationService) Close() error {
	return nil
}
