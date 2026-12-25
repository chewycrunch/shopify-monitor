package monitor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/chewycrunch/shopify-monitor/internal/proxy"
)

// fakeAddresses is a scripted address pool. Each lease it hands out has an id;
// resting a lease records its id. avail decides how many addresses a draw may
// return, given how many draws have happened before it.
type fakeAddresses struct {
	srv *httptest.Server

	mu     sync.Mutex
	draws  int
	nextID int
	rested []int
	usedBy map[int]int // page → lease id of its first attempt
	avail  func(draw int) int
}

func newFakeAddresses(srv *httptest.Server, avail func(draw int) int) *fakeAddresses {
	return &fakeAddresses{srv: srv, avail: avail, usedBy: map[int]int{}}
}

func (f *fakeAddresses) draw(n int) []Lease {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.draws++
	n = min(n, f.avail(f.draws))

	leases := make([]Lease, n)
	for i := range leases {
		f.nextID++
		id := f.nextID
		leases[i] = Lease{
			Client: f.srv.Client(),
			Rest: func() {
				f.mu.Lock()
				defer f.mu.Unlock()
				f.rested = append(f.rested, id)
			},
		}
	}
	return leases
}

func (f *fakeAddresses) restedIDs() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.rested...)
}

func always(n int) func(int) int { return func(int) int { return n } }

// A 429 rests the address that drew it; the retry draws another, and the page
// still arrives this cycle.
//
// @spec ACQ-REST-001
func TestRateLimitRestsTheAddressThatDrewIt(t *testing.T) {
	var mu sync.Mutex
	limited := false
	srv, _ := scriptedShop(t, pageSize*2+10, func(page, _ int) int {
		mu.Lock()
		defer mu.Unlock()
		if page == 2 && !limited {
			limited = true
			return http.StatusTooManyRequests
		}
		return 0
	})
	pool := newFakeAddresses(srv, always(1))

	crawl, err := FetchAllProducts(context.Background(), srv.URL, pool.draw, 1, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Width 1: lease 1 read page 1, lease 2 drew the 429 on page 2, lease 3
	// retried it.
	if got := pool.restedIDs(); !slices.Equal(got, []int{2}) {
		t.Errorf("rested leases %v, want [2] — the one that drew the 429", got)
	}
	if len(crawl.Missed) != 0 {
		t.Errorf("missed pages %v; the retry through another address should succeed", missedPages(crawl))
	}
}

// @spec ACQ-REST-005
func TestOtherRefusalsDoNotRestAnAddress(t *testing.T) {
	for _, code := range []int{http.StatusServiceUnavailable, http.StatusForbidden, 430} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			srv, _ := scriptedShop(t, pageSize*2+10, func(page, _ int) int {
				if page == 2 {
					return code
				}
				return 0
			})
			pool := newFakeAddresses(srv, always(1))

			if _, err := FetchAllProducts(context.Background(), srv.URL, pool.draw, 1, 0); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got := pool.restedIDs(); len(got) != 0 {
				t.Errorf("a %d rested leases %v; only 429 rests an address", code, got)
			}
		})
	}
}

// A batch narrowed to the addresses available must not skip the pages it
// could not issue: the walk advances by what it sent.
//
// @spec ACQ-REST-006
func TestANarrowedBatchSkipsNoPages(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*6+10, func(int, int) int { return 0 })
	pool := newFakeAddresses(srv, always(2))

	crawl, err := FetchAllProducts(context.Background(), srv.URL, pool.draw, 4, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := pageSize*6 + 10; len(crawl.Products) != want {
		t.Errorf("got %d products, want %d — every page", len(crawl.Products), want)
	}
	for i, p := range crawl.Products {
		if p.ID != int64(i) {
			t.Fatalf("product at index %d has id %d — a page was skipped or repeated", i, p.ID)
		}
	}
	pages, _ := seen.snapshot()
	for page := 1; page <= 7; page++ {
		if n := countRequests(pages, page); n != 1 {
			t.Errorf("page %d requested %d times, want once", page, n)
		}
	}
}

// @spec ACQ-REST-007
func TestNoAddressForARetryFailsThePage(t *testing.T) {
	srv, _ := scriptedShop(t, pageSize*3+10, func(page, _ int) int {
		if page == 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	// Width 2: draw 1 is the batch of pages 1 and 2, draw 2 is page 2's retry,
	// for which nothing is available. Later draws have addresses again.
	pool := newFakeAddresses(srv, func(draw int) int {
		if draw == 2 {
			return 0
		}
		return 2
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, pool.draw, 2, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(crawl.Missed) != 1 || crawl.Missed[0].Page != 2 {
		t.Fatalf("missed pages %v, want [2]", missedPages(crawl))
	}
	if crawl.Missed[0].Attempts != 1 {
		t.Errorf("page 2 records %d attempts, want 1 — no address for a second", crawl.Missed[0].Attempts)
	}
}

// @spec ACQ-REST-008
func TestNoAddressForTheNextBatchEndsTheCrawl(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*10, func(int, int) int { return 0 })
	pool := newFakeAddresses(srv, func(draw int) int {
		if draw == 1 {
			return 2
		}
		return 0
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, pool.draw, 2, 0)
	if err != nil {
		t.Fatalf("a crawl that read page one and then found no address should complete, not fail: %v", err)
	}
	if !crawl.NoAddress {
		t.Error("crawl does not record that it stopped for want of an address")
	}
	if len(crawl.Products) != pageSize*2 {
		t.Errorf("got %d products, want %d", len(crawl.Products), pageSize*2)
	}
	if len(crawl.Missed) != 0 {
		t.Errorf("missed pages %v; pages never issued are not missed", missedPages(crawl))
	}
	if crawl.LastPage != 2 {
		t.Errorf("last page read %d, want 2", crawl.LastPage)
	}
	pages, _ := seen.snapshot()
	if slices.Max(pages) != 2 {
		t.Errorf("highest page requested was %d, want 2", slices.Max(pages))
	}
}

// @spec ACQ-REST-009
func TestNoAddressForThePageOneSkipsTheCrawl(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*3, func(int, int) int { return 0 })
	pool := newFakeAddresses(srv, always(0))

	_, err := FetchAllProducts(context.Background(), srv.URL, pool.draw, 2, 0)
	if !errors.Is(err, ErrNoAddress) {
		t.Fatalf("crawl with no address for page one returned %v, want ErrNoAddress", err)
	}
	if pages, _ := seen.snapshot(); len(pages) != 0 {
		t.Errorf("requested pages %v with no address to send them through", pages)
	}
}

// An unusable pool entry still sends — directly — and is what a 429 rests.
//
// @spec ACQ-REST-001, ACQ-PROXY-006
func TestRateLimitRestsAnUnusableEntryThatWentDirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	pool := poolOf(t, ":8080") // parses, but renders to no usable URL
	m := recordingMonitor(srv.URL, &logRecorder{})
	m.proxyBroker = pool

	if _, err := m.crawl(context.Background()); err == nil {
		t.Fatal("a crawl whose only page was refused with 429 should fail")
	}
	if pool.Available() != 0 {
		t.Error("the entry that drew the 429 is still available")
	}
}

// --- The store's poll loop -------------------------------------------------

// A crawl with no address for its first page is skipped: no failure, no
// recovery, only a debug line. One that stops short after page one succeeds.
//
// Crawl 1 fails on page one (503, three attempts: draws 1–3). Crawl 2 finds no
// address at all (draw 4). Crawl 3 reads page one (draw 5) and finds no address
// for the next batch (draw 6). Crawls after that read the whole catalogue.
//
// @spec ACQ-REST-009, ACQ-REST-013, ACQ-FAIL-017
func TestSkippedAndStoppedCrawlsInThePollLoop(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize+10, func(page, calls int) int {
		if page == 1 && calls <= 3 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	pool := newFakeAddresses(srv, func(draw int) int {
		if draw == 4 || draw == 6 {
			return 0
		}
		return 1
	})
	rec := &logRecorder{}
	m := recordingMonitor(srv.URL, rec)
	m.draw = pool.draw

	watchUntil(t, m, func() bool {
		pages, _ := seen.snapshot()
		return countRequests(pages, 2) >= 1
	})

	var got []string
	for _, r := range rec.records(t) {
		switch r["msg"] {
		case "fetch failed, retrying next cycle":
			got = append(got, "failed:"+strconv.Itoa(intField(t, r, "consecutive_failures")))
		case "fetch recovered":
			got = append(got, "recovered:"+strconv.Itoa(intField(t, r, "after_failures")))
		case "crawl skipped, no address available":
			if r["level"] != "DEBUG" {
				t.Errorf("skipped crawl logged at %v, want DEBUG", r["level"])
			}
			got = append(got, "skipped")
		case "crawl stopped, no address available":
			if r["level"] != "WARN" {
				t.Errorf("stopped crawl logged at %v, want WARN", r["level"])
			}
			if r["last_page"] != float64(1) {
				t.Errorf("stopped crawl names last page %v, want 1", r["last_page"])
			}
			got = append(got, "stopped")
		}
	}

	want := []string{"failed:1", "skipped", "recovered:1", "stopped"}
	if !slices.Equal(got, want) {
		t.Errorf("poll loop reported %v, want %v", got, want)
	}
}

// @spec ACQ-REST-010
func TestBaselineRejectsACrawlThatRanOutOfAddresses(t *testing.T) {
	srv, _ := scriptedShop(t, pageSize*5, func(int, int) int { return 0 })
	pool := newFakeAddresses(srv, func(draw int) int {
		if draw == 1 {
			return 1
		}
		return 0
	})
	m := recordingMonitor(srv.URL, &logRecorder{})
	m.draw = pool.draw

	if err := m.InitializeVariants(context.Background()); err == nil {
		t.Fatal("a baseline that stopped for want of an address should fail")
	}
	if len(m.VariantMap) != 0 {
		t.Errorf("a failed baseline recorded %d variants; none should be recorded", len(m.VariantMap))
	}
}

// A baseline with no address at all is skipped, and says so in a way the
// startup loop can tell from a failure.
//
// @spec ACQ-REST-009
func TestSkippedBaselineIsDistinguishable(t *testing.T) {
	srv, _ := scriptedShop(t, pageSize, func(int, int) int { return 0 })
	m := recordingMonitor(srv.URL, &logRecorder{})
	m.draw = newFakeAddresses(srv, always(0)).draw

	if err := m.InitializeVariants(context.Background()); !errors.Is(err, ErrNoAddress) {
		t.Fatalf("baseline with no address returned %v, want ErrNoAddress", err)
	}
}

// The monitor draws from the real pool by default: one that has rested its
// only address sends nothing.
//
// @spec ACQ-REST-002
func TestMonitorDrawsFromThePool(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	m := NewMonitor(srv.URL, nil, proxy.NewProxyManager(0), 1, 0, time.Minute)
	// The first crawl's page one is refused with 429, which fails the crawl and
	// rests the local address.
	if _, err := m.crawl(context.Background()); err == nil || errors.Is(err, ErrNoAddress) {
		t.Fatalf("first crawl returned %v, want the 429 failure", err)
	}
	_, err := m.crawl(context.Background())

	if !errors.Is(err, ErrNoAddress) {
		t.Errorf("second crawl returned %v, want ErrNoAddress — the local address is resting", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 1 {
		t.Errorf("the store received %d requests, want 1 — none after the 429", requests)
	}
}
