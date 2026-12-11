package geoip

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"
)

// InternetDataService 使用 InternetData (api.internetdata.io) 实现 GeoIPService 接口，无需 API key。
type InternetDataService struct {
	Client  *http.Client
	BaseURL string
}

// internetDataResponse 只定义我们需要的字段。
type internetDataResponse struct {
	Location struct {
		Country     string `json:"country"`
		CountryName string `json:"country_name"`
	} `json:"location"`
}

// NewInternetDataService 创建并返回一个 InternetDataService 的新实例。
func NewInternetDataService() (*InternetDataService, error) {
	return &InternetDataService{
		Client: &http.Client{
			Timeout: 5 * time.Second,
		},
		BaseURL: "https://api.internetdata.io",
	}, nil
}

// Name 返回服务的名称。
func (s *InternetDataService) Name() string {
	return "internetdata.io"
}

// GetGeoInfo 使用 InternetData 检索给定 IP 地址的国家信息。
func (s *InternetDataService) GetGeoInfo(ip net.IP) (*GeoInfo, error) {
	apiURL := fmt.Sprintf("%s/%s", strings.TrimRight(s.BaseURL, "/"), ip.String())

	resp, err := s.Client.Get(apiURL)
	if err != nil {
		return nil, fmt.Errorf("failed to get geo info from internetdata.io: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("internetdata.io returned non-200 status code: %d", resp.StatusCode)
	}

	var apiResp internetDataResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return nil, fmt.Errorf("failed to decode internetdata.io response: %w", err)
	}

	// 私有/保留地址返回 200 但没有国家代码
	if apiResp.Location.Country == "" {
		return nil, fmt.Errorf("internetdata.io returned empty geo info for ip: %s", ip.String())
	}

	return &GeoInfo{
		ISOCode: apiResp.Location.Country,
		Name:    apiResp.Location.CountryName,
	}, nil
}

// UpdateDatabase 对于 Web 服务是一个空操作。
func (s *InternetDataService) UpdateDatabase() error {
	return nil
}

// Close 对于 Web 服务是一个空操作。
func (s *InternetDataService) Close() error {
	return nil
}
