package geoip

import (
	"net"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/komari-monitor/komari/internal/config"
	logger "github.com/komari-monitor/komari/utils/log"
	"github.com/patrickmn/go-cache"
)

var CurrentProvider GeoIPService
var geoCache *cache.Cache
var providerMu sync.RWMutex
var reloadMu sync.Mutex

type GeoInfo struct {
	ISOCode string
	Name    string
}

func init() {
	CurrentProvider = &EmptyProvider{}
	geoCache = cache.New(48*time.Hour, 1*time.Hour)
}

// GeoIPService 接口定义了获取地理位置信息的核心方法。
// 任何实现此接口的类型都可以作为地理位置服务提供者。
type GeoIPService interface {
	Name() string

	GetGeoInfo(ip net.IP) (*GeoInfo, error)

	UpdateDatabase() error

	Close() error
}

func GetRegionUnicodeEmoji(isoCode string) string {
	if len(isoCode) != 2 {
		return ""
	}
	isoCode = strings.ToUpper(isoCode)

	if !unicode.IsLetter(rune(isoCode[0])) || !unicode.IsLetter(rune(isoCode[1])) {
		return ""
	}

	rune1 := rune(0x1F1E6 + (rune(isoCode[0]) - 'A'))
	rune2 := rune(0x1F1E6 + (rune(isoCode[1]) - 'A'))
	return string(rune1) + string(rune2)
}

func InitGeoIp() {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	conf, err := config.GetMany(map[string]any{
		config.GeoIpEnabledKey:  true,
		config.GeoIpProviderKey: "ipinfo",
	})
	if err != nil {
		logger.Error("geoip", "failed to read configuration", "error", err)
		return
	}
	if !conf[config.GeoIpEnabledKey].(bool) {
		replaceProvider(&EmptyProvider{})
		return
	}
	var next GeoIPService
	switch conf[config.GeoIpProviderKey].(string) {
	case "mmdb":
		next, err = NewMaxMindGeoIPService()
	case "ip-api":
		next, err = NewIPAPIService()
	case "geojs":
		next, err = NewGeoJSService()
	case "ipinfo":
		next, err = NewIPInfoService()
	default:
		next = &EmptyProvider{}
	}
	if err != nil {
		logger.Error("geoip", "provider initialization failed", "error", err)
		return
	}
	if err := replaceProvider(next); err != nil {
		logger.Error("geoip", "close old provider", "error", err)
	}
}

func replaceProvider(next GeoIPService) error {
	providerMu.Lock()
	defer providerMu.Unlock()
	old := CurrentProvider
	CurrentProvider = next
	geoCache.Flush()
	return old.Close()
}

// Shutdown 关闭当前 GeoIP provider 持有的资源（如 mmdb 文件句柄）。供关闭流程调用。
func Shutdown() error {
	reloadMu.Lock()
	defer reloadMu.Unlock()
	return replaceProvider(&EmptyProvider{})
}

func GetGeoInfo(ip net.IP) (*GeoInfo, error) {
	providerMu.RLock()
	defer providerMu.RUnlock()
	providerName := CurrentProvider.Name()
	cacheKey := providerName + ":" + ip.String()

	if cachedInfo, found := geoCache.Get(cacheKey); found {
		return cachedInfo.(*GeoInfo), nil
	}

	info, err := CurrentProvider.GetGeoInfo(ip)
	if err == nil && info != nil {
		geoCache.Set(cacheKey, info, cache.DefaultExpiration)
	}
	return info, err
}

func UpdateDatabase() error {
	providerMu.RLock()
	defer providerMu.RUnlock()
	err := CurrentProvider.UpdateDatabase()
	if err == nil {
		geoCache.Flush()
		logger.Info("geoip", "cache cleared due to database update")
	}
	return err
}
