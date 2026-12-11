package geoip

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func newTestInternetDataService(t *testing.T, status int, body string) (*InternetDataService, *string) {
	t.Helper()
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	s, err := NewInternetDataService()
	if err != nil {
		t.Fatal(err)
	}
	s.BaseURL = srv.URL
	return s, &gotPath
}

func TestInternetDataServiceGetGeoInfo(t *testing.T) {
	s, gotPath := newTestInternetDataService(t, http.StatusOK, `{"ip":"8.8.8.8","location":{"country":"US","country_name":"United States"}}`)

	info, err := s.GetGeoInfo(net.ParseIP("8.8.8.8"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.ISOCode != "US" || info.Name != "United States" {
		t.Fatalf("got %+v", info)
	}
	if *gotPath != "/8.8.8.8" {
		t.Fatalf("requested path %q", *gotPath)
	}
}

func TestInternetDataServiceIPv6(t *testing.T) {
	s, gotPath := newTestInternetDataService(t, http.StatusOK, `{"ip":"2001:4860:4860::8888","location":{"country":"US","country_name":"United States"}}`)

	info, err := s.GetGeoInfo(net.ParseIP("2001:4860:4860::8888"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if info.ISOCode != "US" {
		t.Fatalf("got %+v", info)
	}
	if *gotPath != "/2001:4860:4860::8888" {
		t.Fatalf("requested path %q", *gotPath)
	}
}

func TestInternetDataServiceEmptyCountry(t *testing.T) {
	s, _ := newTestInternetDataService(t, http.StatusOK, `{"ip":"10.0.0.1","is_bogon":true}`)

	if _, err := s.GetGeoInfo(net.ParseIP("10.0.0.1")); err == nil {
		t.Fatal("expected an error for an answer with no country")
	}
}

func TestInternetDataServiceNon200(t *testing.T) {
	s, _ := newTestInternetDataService(t, http.StatusTooManyRequests, `{"error":"too many requests"}`)

	if _, err := s.GetGeoInfo(net.ParseIP("8.8.8.8")); err == nil {
		t.Fatal("expected an error for a non-200 answer")
	}
}
