package qq

import (
	"github.com/komari-monitor/komari/internal/ttlcache"
	"github.com/komari-monitor/komari/web/oauth/factory"
)

func init() {
	factory.RegisterOidcProvider(func() factory.IOidcProvider {
		return &QQ{}
	})
}

type QQ struct {
	Addition
	stateCache *ttlcache.Cache[string, bool] // 用于存储state和用户信息的映射
}

type Addition struct {
	AggregationURL string `json:"aggregation_url" required:"true" default:"https://login.qjqq.cn"` // 聚合登录地址
	AppId          string `json:"app_id" required:"true"`
	AppKey         string `json:"app_key" required:"true"`
	LoginType      string `json:"login_type" required:"true"` // 登录方式，如qq, google等
}
