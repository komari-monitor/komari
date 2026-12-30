package geoip

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInternetDataProvider(t *testing.T) {
	var gotPath string
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	old := internetDataBaseURL
	internetDataBaseURL = srv.URL
	t.Cleanup(func() { internetDataBaseURL = old })
	p := httpProviders["internetdata"]

	status, body = http.StatusOK, `{"ip":"8.8.8.8","location":{"country":"US","country_name":"United States"}}`
	info, err := p.GetGeoInfo(net.ParseIP("8.8.8.8"))
	if err != nil || info.ISOCode != "US" || info.Name != "United States" || gotPath != "/8.8.8.8" {
		t.Fatalf("v4: info=%+v err=%v path=%q", info, err, gotPath)
	}

	info, err = p.GetGeoInfo(net.ParseIP("2001:4860:4860::8888"))
	if err != nil || info.ISOCode != "US" || gotPath != "/2001:4860:4860::8888" {
		t.Fatalf("v6: info=%+v err=%v path=%q", info, err, gotPath)
	}

	status, body = http.StatusOK, `{"ip":"10.0.0.1","is_bogon":true}`
	if _, err := p.GetGeoInfo(net.ParseIP("10.0.0.1")); err == nil {
		t.Fatal("expected error for empty country")
	}

	status, body = http.StatusTooManyRequests, `{"error":"too many requests"}`
	if _, err := p.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
		t.Fatal("expected error for non-200")
	}
}

func TestIP2LocationProvider(t *testing.T) {
	var gotAuth string
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if r.URL.Query().Get("ip") == "" {
			t.Errorf("missing ip query parameter")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	old := ip2locationAPIURL
	ip2locationAPIURL = srv.URL + "/"
	t.Cleanup(func() { ip2locationAPIURL = old })
	p := httpProviders["ip2location"]

	t.Setenv("KOMARI_IP2LOCATION_API_KEY", "")
	status, body = http.StatusOK, `{"ip":"8.8.8.8","country_code":"US","country_name":"United States of America"}`
	info, err := p.GetGeoInfo(net.ParseIP("8.8.8.8"))
	if err != nil || info.ISOCode != "US" || info.Name != "United States of America" || gotAuth != "" {
		t.Fatalf("no key: info=%+v err=%v auth=%q", info, err, gotAuth)
	}

	t.Setenv("KOMARI_IP2LOCATION_API_KEY", "test-key")
	status, body = http.StatusOK, `{"country_code":"DE","country_name":"Germany"}`
	if _, err := p.GetGeoInfo(net.ParseIP("2001:db8::1")); err != nil || gotAuth != "Bearer test-key" {
		t.Fatalf("with key: err=%v auth=%q", err, gotAuth)
	}

	status, body = http.StatusOK, `{"ip":"10.0.0.1","country_code":null,"country_name":null}`
	if _, err := p.GetGeoInfo(net.ParseIP("10.0.0.1")); err == nil {
		t.Fatal("expected error for private ip")
	}

	status, body = http.StatusBadRequest, `{"error":{"error_code":10001,"error_message":"Invalid IP address."}}`
	if _, err := p.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
		t.Fatal("expected error for API error response")
	}
}

func TestIPWhoOrgProvider(t *testing.T) {
	var requests int
	var gotPath, gotKey string
	var status int
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		gotPath = r.URL.Path
		gotKey = r.Header.Get("X-API-Key")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	if got := httpProviders["ipwhoorg"].url("8.8.8.8"); got != "https://api.ipwho.org/ip/8.8.8.8" {
		t.Fatalf("url = %q", got)
	}
	old := ipwhoOrgBaseURL
	ipwhoOrgBaseURL = srv.URL
	t.Cleanup(func() { ipwhoOrgBaseURL = old })
	p := httpProviders["ipwhoorg"]

	t.Setenv("KOMARI_IPWHOORG_API_KEY", "")
	// The API's real reply to a request without a key.
	status, body = http.StatusUnauthorized, `{"error":"missing_api_key"}`
	_, err := p.GetGeoInfo(net.ParseIP("8.8.8.8"))
	if err == nil || !strings.Contains(err.Error(), "KOMARI_IPWHOORG_API_KEY") || gotKey != "" || requests != 1 {
		t.Fatalf("no key: err=%v key header=%q requests=%d", err, gotKey, requests)
	}

	t.Setenv("KOMARI_IPWHOORG_API_KEY", "test-key")
	// Real API responses, with the unused "userAgent" object removed.
	for _, tc := range []struct{ ip, body string }{
		{"18.3.8.190", `{"success":true,"data":{"ip":"18.3.8.190","geoLocation":{"continent":"North America","continentCode":"NA","country":"United States","countryCode":"US","capital":"Washington","region":"Massachusetts","regionCode":"MA","city":"Cambridge","postal_Code":"02139","dial_code":"+1","is_in_eu":false,"latitude":42.3649,"longitude":-71.0987,"accuracy_radius":20},"timezone":{"time_zone":"America/New_York","abbr":"EST","offset":-18000,"is_dst":false,"utc":"-05:00","current_time":"2026-12-29T01:15:30-05:00"},"flag":{"flag_Icon":"🇺🇸","flag_unicode":"U+1F1FA U+1F1F8"},"currency":{"code":"USD","symbol":"$","name":"US Dollar","name_plural":"US dollars"},"connection":{"asn_number":3,"asn_org":"Massachusetts Institute of Technology","isp":"Massachusetts Institute of Technology","org":"Massachusetts Institute of Technology","domain":null,"connection_type":"Cable/DSL"},"security":{"isVpn":false,"isTor":false,"isThreat":"low"}}}`},
		{"8.8.8.8", `{"success":true,"data":{"ip":"8.8.8.8","geoLocation":{"continent":"North America","continentCode":"NA","country":"United States","countryCode":"US","capital":"Washington","region":null,"regionCode":null,"city":null,"postal_Code":null,"dial_code":"+1","is_in_eu":false,"latitude":37.751,"longitude":-97.822,"accuracy_radius":1000},"timezone":{"time_zone":"America/Chicago","abbr":"CST","offset":-21600,"is_dst":false,"utc":"-06:00","current_time":"2026-12-28T23:57:22-06:00"},"flag":{"flag_Icon":"🇺🇸","flag_unicode":"U+1F1FA U+1F1F8"},"currency":{"code":"USD","symbol":"$","name":"US Dollar","name_plural":"US dollars"},"connection":{"asn_number":15169,"asn_org":"Google LLC","isp":"Google","org":"Google","domain":null,"connection_type":"Corporate"},"security":{"isVpn":false,"isTor":false,"isThreat":"low"}}}`},
		{"2001:4860:4860::8888", `{"success":true,"data":{"ip":"2001:4860:4860::8888","geoLocation":{"continent":"North America","continentCode":"NA","country":"United States","countryCode":"US","capital":"Washington","region":null,"regionCode":null,"city":null,"postal_Code":null,"dial_code":"+1","is_in_eu":false,"latitude":37.751,"longitude":-97.822,"accuracy_radius":1000},"timezone":{"time_zone":"America/Chicago","abbr":"CST","offset":-21600,"is_dst":false,"utc":"-06:00","current_time":"2026-12-29T00:15:30-06:00"},"flag":{"flag_Icon":"🇺🇸","flag_unicode":"U+1F1FA U+1F1F8"},"currency":{"code":"USD","symbol":"$","name":"US Dollar","name_plural":"US dollars"},"connection":{"asn_number":15169,"asn_org":"Google LLC","isp":"Google","org":"Google","domain":null,"connection_type":"Corporate"},"security":{"isVpn":false,"isTor":false,"isThreat":"low"}}}`},
	} {
		status, body = http.StatusOK, tc.body
		info, err := p.GetGeoInfo(net.ParseIP(tc.ip))
		if err != nil || info.ISOCode != "US" || info.Name != "United States" {
			t.Fatalf("%s: info=%+v err=%v", tc.ip, info, err)
		}
		if gotPath != "/ip/"+tc.ip || gotKey != "test-key" {
			t.Fatalf("%s: path=%q key=%q", tc.ip, gotPath, gotKey)
		}
	}

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"reserved address", http.StatusNotFound, `{"success":false,"message":"Reserved range/Invalid IP address"}`},
		{"invalid key", http.StatusUnauthorized, `{"error":"invalid_api_key"}`},
		{"success false", http.StatusOK, `{"success":false,"message":"Reserved range/Invalid IP address"}`},
		{"no country code", http.StatusOK, `{"success":true,"data":{}}`},
		{"bad country code", http.StatusOK, `{"success":true,"data":{"geoLocation":{"countryCode":"USA"}}}`},
		{"not JSON", http.StatusOK, `<html></html>`},
	} {
		status, body = tc.status, tc.body
		if info, err := p.GetGeoInfo(net.ParseIP("203.0.113.9")); err == nil {
			t.Fatalf("%s: expected error, got %+v", tc.name, info)
		}
	}
}

func TestEmptyGeoIPProviderReturnsError(t *testing.T) {
	providerMu.Lock()
	old := currentProvider
	currentProvider = nil
	providerMu.Unlock()
	t.Cleanup(func() {
		providerMu.Lock()
		currentProvider = old
		providerMu.Unlock()
	})

	if _, err := GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
		t.Fatal("expected GetGeoInfo to return error when provider is empty")
	}
	if err := UpdateDatabase(); err == nil {
		t.Fatal("expected UpdateDatabase to return error when provider is empty")
	}
}
