package monitor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/chewycrunch/shopify-monitor/internal/proxy"
)

// @spec ACQ-PROXY-003, ACQ-PROXY-004
func TestEffectiveWidth(t *testing.T) {
	tests := []struct {
		name                 string
		configured, poolSize int
		want                 int
	}{
		{"pool smaller than configured", 5, 3, 3},
		{"pool equal to configured", 5, 5, 5},
		{"pool larger than configured", 5, 10, 5},
		{"single proxy", 5, 1, 1},
		{"no proxies", 5, 0, 1},
		{"no proxies, configured serial", 1, 0, 1},
		{"configured below one", 0, 3, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EffectiveWidth(tt.configured, tt.poolSize); got != tt.want {
				t.Errorf("EffectiveWidth(%d, %d) = %d, want %d", tt.configured, tt.poolSize, got, tt.want)
			}
		})
	}
}

// slowShop serves a catalogue of full pages followed by an empty one, holding
// each request long enough for concurrent ones to overlap, and records the most
// requests it ever had in flight at once.
//
// It answers proxied requests too — a proxy request is the same GET with an
// absolute URL — so it can stand in for the proxies as well as the store.
func slowShop(t *testing.T, fullPages int) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	inFlight, peak := 0, 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()

		time.Sleep(20 * time.Millisecond)

		page := 1
		if v, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && v > 0 {
			page = v
		}
		writeCataloguePage(t, w, page, fullPages*pageSize)
	}))
	t.Cleanup(srv.Close)

	return srv, func() int {
		mu.Lock()
		defer mu.Unlock()
		return peak
	}
}

// poolOf loads a proxy pool from entries, as the proxies file would.
func poolOf(t *testing.T, entries ...string) *proxy.ProxyManager {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proxies.txt")
	contents := ""
	for _, e := range entries {
		contents += e + "\n"
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	pm := proxy.NewProxyManager(len(entries))
	if err := pm.LoadProxiesFromFile(f); err != nil {
		t.Fatal(err)
	}
	return pm
}

// A batch wider than the pool would put two of its requests through one
// address at once. Two proxies, five configured workers: no more than two
// requests may be in flight.
//
// @spec ACQ-PROXY-003
func TestCrawlConcurrencyIsBoundedByThePool(t *testing.T) {
	srv, peak := slowShop(t, 6)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	// Two entries addressing the same test server, which also plays the proxy.
	pool := poolOf(t, "127.0.0.1:"+u.Port(), "localhost:"+u.Port())

	m := NewMonitor(srv.URL, nil, pool, 5, 0, 0)
	if err := m.InitializeVariants(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := peak(); got > 2 {
		t.Errorf("%d page requests were in flight at once through a pool of 2 proxies; want at most 2", got)
	}
}

// With no proxies every request leaves from the one local address, so a crawl
// issues its pages one at a time whatever the configured width.
//
// @spec ACQ-PROXY-004
func TestCrawlIsSerialWithoutProxies(t *testing.T) {
	srv, peak := slowShop(t, 4)

	m := NewMonitor(srv.URL, nil, proxy.NewProxyManager(0), 5, 0, 0)
	if err := m.InitializeVariants(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := peak(); got != 1 {
		t.Errorf("%d page requests were in flight at once with no proxies; want 1", got)
	}
}

// Running without proxies is announced once at startup, not on every page.
//
// @spec ACQ-PROXY-005
func TestNoProxyIsNotReportedPerRequest(t *testing.T) {
	rec := &logRecorder{}
	m := recordingMonitor("http://store.test", rec)

	for range 3 {
		if got := m.leases(1); len(got) != 1 || got[0].Client == nil {
			t.Fatal("no direct client drawn from an empty pool")
		}
	}

	if got := rec.records(t); len(got) != 0 {
		t.Errorf("drawing clients from an empty pool logged %d records (%v); want none", len(got), got)
	}
}
