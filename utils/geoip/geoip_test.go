package geoip

import (
	"net"
	"net/http"
	"net/http/httptest"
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
