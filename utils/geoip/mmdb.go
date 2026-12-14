package geoip

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/komari-monitor/komari/database/auditlog"
	logger "github.com/komari-monitor/komari/utils/log"
	"github.com/oschwald/maxminddb-golang"
)

const mmdbDownloadURL = "https://raw.githubusercontent.com/Loyalsoldier/geoip/release/GeoLite2-Country.mmdb"

var (
	GeoIpFilePath = "./data/GeoLite2-Country.mmdb"
	mmdbClient    = &http.Client{Timeout: 60 * time.Second}
)

type maxMindService struct {
	reader *maxminddb.Reader
	path   string
	mu     sync.RWMutex
}

func (s *maxMindService) Name() string { return "MaxMind" }

func newMaxMindService() (*maxMindService, error) {
	s := &maxMindService{path: GeoIpFilePath}
	if err := os.MkdirAll(filepath.Dir(s.path), os.ModePerm); err != nil {
		auditlog.Log("", "", fmt.Sprintf("Failed to create data directory for MaxMind database: path=%s, error=%v", s.path, err), "error")
		return nil, fmt.Errorf("failed to create data directory for MaxMind database: %w", err)
	}
	if _, err := os.Stat(s.path); os.IsNotExist(err) {
		if err := s.UpdateDatabase(); err != nil {
			auditlog.Log("", "", fmt.Sprintf("Failed to download initial MaxMind database: url=%s, path=%s, error=%v", mmdbDownloadURL, s.path, err), "error")
			return nil, fmt.Errorf("failed to download initial MaxMind database: %w", err)
		}
		return s, nil
	}
	if err := s.open(); err != nil {
		auditlog.Log("", "", fmt.Sprintf("Failed to initialize MaxMind database: path=%s, error=%v", s.path, err), "error")
		return nil, fmt.Errorf("failed to initialize MaxMind database: %w", err)
	}
	return s, nil
}

func (s *maxMindService) open() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reader != nil {
		_ = s.reader.Close()
		s.reader = nil
	}
	r, err := maxminddb.Open(s.path)
	if err != nil {
		return fmt.Errorf("error opening MaxMind database at %s: %w", s.path, err)
	}
	s.reader = r
	return nil
}

func (s *maxMindService) GetGeoInfo(ip net.IP) (*GeoInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.reader == nil {
		return nil, fmt.Errorf("MaxMind database is not initialized or failed to open")
	}
	var rec struct {
		Country struct {
			ISOCode string            `maxminddb:"iso_code"`
			Names   map[string]string `maxminddb:"names"`
		} `maxminddb:"country"`
	}
	if err := s.reader.Lookup(ip, &rec); err != nil {
		return nil, fmt.Errorf("error looking up IP %s in MaxMind database: %w", ip.String(), err)
	}
	name := rec.Country.Names["en"]
	if name == "" {
		name = rec.Country.ISOCode
	}
	return &GeoInfo{ISOCode: rec.Country.ISOCode, Name: name}, nil
}

func (s *maxMindService) UpdateDatabase() error {
	s.mu.Lock()
	resp, err := mmdbClient.Get(mmdbDownloadURL)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("failed to initiate MaxMind database download: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		s.mu.Unlock()
		return fmt.Errorf("failed to download MaxMind database: HTTP status %s", resp.Status)
	}
	out, err := os.Create(s.path)
	if err != nil {
		s.mu.Unlock()
		return fmt.Errorf("failed to create MaxMind database file at %s: %w", s.path, err)
	}
	_, copyErr := io.Copy(out, resp.Body)
	closeErr := out.Close()
	s.mu.Unlock()
	if copyErr != nil {
		return fmt.Errorf("failed to write MaxMind database file: %w", copyErr)
	}
	if closeErr != nil {
		return closeErr
	}
	return s.open()
}

func (s *maxMindService) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reader != nil {
		err := s.reader.Close()
		s.reader = nil
		if err != nil {
			return fmt.Errorf("error closing MaxMind database: %w", err)
		}
	}
	logger.Info("geoip", "MaxMind GeoIP service closed.")
	return nil
}
