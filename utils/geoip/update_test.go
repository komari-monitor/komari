package geoip

// Failed downloads must leave the stored database intact, including during a provider reload.
import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestInvalidUpdatePreservesGeoDatabase(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("invalid response")) }))
	defer srv.Close()
	old := GeoIpUrl
	GeoIpUrl = srv.URL
	t.Cleanup(func() { GeoIpUrl = old })
	path := filepath.Join(t.TempDir(), "country.mmdb")
	if err := os.WriteFile(path, []byte("previous"), 0600); err != nil {
		t.Fatal(err)
	}
	s := &MaxMindGeoIPService{dbFilePath: path}
	if err := s.UpdateDatabase(); err == nil {
		t.Fatal("invalid database accepted")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "previous" {
		t.Fatalf("previous database: %s, %v", data, err)
	}
}
