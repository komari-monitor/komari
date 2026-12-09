package geoip

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newIP2LocationTestServer(t *testing.T, status int, body string, gotAuth *string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotAuth != nil {
			*gotAuth = r.Header.Get("Authorization")
		}
		if r.URL.Query().Get("ip") == "" {
			t.Errorf("missing ip query parameter")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	old := ip2locationAPIURL
	ip2locationAPIURL = srv.URL + "/"
	t.Cleanup(func() {
		ip2locationAPIURL = old
		srv.Close()
	})
}

func TestIP2LocationGetGeoInfo(t *testing.T) {
	var auth string
	newIP2LocationTestServer(t, http.StatusOK, `{"ip":"8.8.8.8","country_code":"US","country_name":"United States of America","region_name":"California","city_name":"Mountain View","latitude":37.38605,"longitude":-122.08385,"zip_code":"94043","time_zone":"-08:00","asn":"15169","as":"Google LLC","is_proxy":false}`, &auth)

	s, _ := NewIP2LocationService()
	s.APIKey = ""
	info, err := s.GetGeoInfo(net.ParseIP("8.8.8.8"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.ISOCode != "US" || info.Name != "United States of America" {
		t.Fatalf("unexpected geo info: %+v", info)
	}
	if auth != "" {
		t.Fatalf("expected no Authorization header without a key, got %q", auth)
	}
}

func TestIP2LocationSendsAPIKey(t *testing.T) {
	var auth string
	newIP2LocationTestServer(t, http.StatusOK, `{"country_code":"DE","country_name":"Germany"}`, &auth)

	s, _ := NewIP2LocationService()
	s.APIKey = "test-key"
	if _, err := s.GetGeoInfo(net.ParseIP("2001:db8::1")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if auth != "Bearer test-key" {
		t.Fatalf("expected Bearer key, got %q", auth)
	}
}

func TestIP2LocationPrivateAddress(t *testing.T) {
	newIP2LocationTestServer(t, http.StatusOK, `{"ip":"10.0.0.1","country_code":null,"country_name":null,"is_proxy":false}`, nil)

	s, _ := NewIP2LocationService()
	if _, err := s.GetGeoInfo(net.ParseIP("10.0.0.1")); err == nil {
		t.Fatal("expected an error for an address without a country")
	}
}

func TestIP2LocationErrorResponse(t *testing.T) {
	newIP2LocationTestServer(t, http.StatusBadRequest, `{"error":{"error_code":10001,"error_message":"Invalid IP address."}}`, nil)

	s, _ := NewIP2LocationService()
	if _, err := s.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
		t.Fatal("expected an error for an API error response")
	}
}
