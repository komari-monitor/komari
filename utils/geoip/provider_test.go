package geoip

// Concurrent readers must finish before a replaced provider is closed.
import (
	"net"
	"sync/atomic"
	"testing"
)

type blockingProvider struct {
	EmptyProvider
	entered, resume chan struct{}
	closed          atomic.Bool
}

func (p *blockingProvider) GetGeoInfo(net.IP) (*GeoInfo, error) {
	close(p.entered)
	<-p.resume
	return &GeoInfo{ISOCode: "TW"}, nil
}

func (p *blockingProvider) Close() error { p.closed.Store(true); return nil }

func TestGeoProviderRetiresAfterLookup(t *testing.T) {
	p := &blockingProvider{entered: make(chan struct{}), resume: make(chan struct{})}
	if err := replaceProvider(p); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _, _ = GetGeoInfo(net.IPv4(192, 0, 2, 1)) }()
	<-p.entered
	if providerMu.TryLock() {
		providerMu.Unlock()
		close(p.resume)
		<-done
		t.Fatal("lookup did not hold a provider lease")
	}
	retired := make(chan error, 1)
	go func() { retired <- replaceProvider(&EmptyProvider{}) }()
	close(p.resume)
	<-done
	if err := <-retired; err != nil || !p.closed.Load() {
		t.Fatalf("provider was not retired: %v", err)
	}
	if _, err := GetGeoInfo(net.IPv4(192, 0, 2, 1)); err == nil {
		t.Fatal("retired provider's result remained cached")
	}
}
