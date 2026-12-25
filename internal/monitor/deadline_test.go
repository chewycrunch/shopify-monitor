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
)

const testDeadline = 150 * time.Millisecond

// hangingShop serves a catalogue of `total` products, except that pages for
// which hang reports true never answer: they wait until the client gives up.
// It records every page requested and how many requests were cut off.
func hangingShop(t *testing.T, total int, hang func(page int) bool) (*httptest.Server, *pageLog, func() int) {
	t.Helper()
	seen := &pageLog{}
	var mu sync.Mutex
	cutOff := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if v, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && v > 0 {
			page = v
		}
		seen.add(page, pageSize)

		if hang(page) {
			<-r.Context().Done()
			mu.Lock()
			cutOff++
			mu.Unlock()
			return
		}
		writeCataloguePage(t, w, page, total)
	}))
	t.Cleanup(srv.Close)

	return srv, seen, func() int {
		mu.Lock()
		defer mu.Unlock()
		return cutOff
	}
}

// crawlWithDeadline runs one uncapped crawl two pages wide under testDeadline.
func crawlWithDeadline(t *testing.T, srv *httptest.Server) (Crawl, time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testDeadline)
	defer cancel()
	start := time.Now()
	crawl, err := FetchAllProducts(ctx, srv.URL, direct(srv), 2, 0)
	return crawl, time.Since(start), err
}

// The deadline cancels what is in flight and asks for nothing more.
//
// @spec ACQ-FAIL-002
func TestCrawlDeadlineCancelsRequestsInFlight(t *testing.T) {
	srv, seen, cutOff := hangingShop(t, pageSize*20, func(page int) bool { return page >= 3 })

	_, elapsed, err := crawlWithDeadline(t, srv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if elapsed > time.Second {
		t.Errorf("crawl took %v against a %v deadline", elapsed, testDeadline)
	}
	// The server notices the hang-up a moment after the client does.
	waitFor(t, func() bool { return cutOff() == 2 })

	pages, _ := seen.snapshot()
	if slices.Max(pages) != 4 {
		t.Errorf("highest page requested was %d; nothing past the cut-off batch (3–4) should be asked for", slices.Max(pages))
	}
}

// A watch crawl keeps what it read before the deadline. The cut-off batch's
// unfinished pages are missed; pages never reached are not.
//
// @spec ACQ-FAIL-019
func TestCrawlDeadlineKeepsPagesAlreadyRead(t *testing.T) {
	tests := []struct {
		name         string
		hang         func(page int) bool
		wantProducts int
		wantMissed   []int
		wantLastPage int
	}{
		{"whole batch cut off", func(p int) bool { return p >= 3 }, pageSize * 2, []int{3, 4}, 2},
		{"half a batch cut off", func(p int) bool { return p >= 4 }, pageSize * 3, []int{4}, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, _, _ := hangingShop(t, pageSize*20, tt.hang)

			crawl, _, err := crawlWithDeadline(t, srv)
			if err != nil {
				t.Fatalf("a crawl reaching its deadline after page one should complete, not fail: %v", err)
			}
			if !crawl.DeadlineReached {
				t.Error("crawl does not record that it reached the deadline")
			}
			if len(crawl.Products) != tt.wantProducts {
				t.Errorf("got %d products, want %d", len(crawl.Products), tt.wantProducts)
			}
			if got := missedPages(crawl); !slices.Equal(got, tt.wantMissed) {
				t.Errorf("missed pages %v, want %v — only the cut-off batch's unfinished pages", got, tt.wantMissed)
			}
			if crawl.LastPage != tt.wantLastPage {
				t.Errorf("last page read %d, want %d", crawl.LastPage, tt.wantLastPage)
			}
		})
	}
}

// When the cut-off batch also holds the short page, the catalogue's end was
// reached: pages before it that were cut off are missed, and nothing past it is.
//
// @spec ACQ-FAIL-019, ACQ-FAIL-003
func TestCrawlDeadlineInTheFinalBatch(t *testing.T) {
	srv, _, _ := hangingShop(t, pageSize*3+10, func(p int) bool { return p == 3 })

	crawl, _, err := crawlWithDeadline(t, srv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := missedPages(crawl); !slices.Equal(got, []int{3}) {
		t.Errorf("missed pages %v, want [3]", got)
	}
	if want := pageSize*2 + 10; len(crawl.Products) != want {
		t.Errorf("got %d products, want %d", len(crawl.Products), want)
	}
	if !crawl.DeadlineReached {
		t.Error("the deadline cancelled page 3; the crawl should say it was reached")
	}
}

// @spec ACQ-FAIL-021
func TestCrawlDeadlineBeforeTheFirstPageFails(t *testing.T) {
	srv, _, _ := hangingShop(t, pageSize*5, func(p int) bool { return p == 1 })

	if _, _, err := crawlWithDeadline(t, srv); err == nil {
		t.Fatal("a crawl that never read its first page should fail")
	}
}

// The deadline can fall between two batches, with nothing in flight and so
// nothing missed. The crawl must still say it stopped short.
//
// @spec ACQ-FAIL-002, ACQ-FAIL-019
func TestCrawlDeadlineBetweenBatches(t *testing.T) {
	srv, seen, _ := hangingShop(t, pageSize*20, func(int) bool { return false })
	pauseBeforeBatch(t, 3, 2*testDeadline)

	crawl, _, err := crawlWithDeadline(t, srv)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !crawl.DeadlineReached {
		t.Error("crawl does not record that it reached the deadline")
	}
	if len(crawl.Missed) != 0 {
		t.Errorf("missed pages %v; nothing was in flight when the deadline passed", missedPages(crawl))
	}
	pages, _ := seen.snapshot()
	if slices.Max(pages) != 2 {
		t.Errorf("highest page requested was %d; no batch should start after the deadline", slices.Max(pages))
	}
}

// pauseBeforeBatch holds the crawl for d before it issues the batch starting at
// page `at`, so a test can place the deadline exactly between two batches.
func pauseBeforeBatch(t *testing.T, at int, d time.Duration) {
	t.Helper()
	beforeBatch = func(start int) {
		if start == at {
			time.Sleep(d)
		}
	}
	t.Cleanup(func() { beforeBatch = nil })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// --- The store's poll loop -------------------------------------------------

// @spec ACQ-FAIL-020
func TestWatchCrawlReportsReachingTheDeadline(t *testing.T) {
	srv, seen, _ := hangingShop(t, pageSize*20, func(p int) bool { return p >= 3 })
	rec := &logRecorder{}
	m := recordingMonitor(srv.URL, rec)
	m.pageWorkers = 2
	m.crawlTimeout = testDeadline

	watchUntil(t, m, func() bool {
		pages, _ := seen.snapshot()
		return countRequests(pages, 1) >= 3
	})

	pages, _ := seen.snapshot()
	reports := withMessage(rec.records(t), "crawl reached deadline")
	if len(reports) < 2 || len(reports) > countRequests(pages, 1) {
		t.Fatalf("%d deadline reports across %d crawls; want one per finished crawl", len(reports), countRequests(pages, 1))
	}
	for _, r := range reports {
		if r["level"] != "WARN" {
			t.Errorf("deadline report at level %v, want WARN", r["level"])
		}
		if r["last_page"] != float64(2) {
			t.Errorf("deadline report names last page %v, want 2", r["last_page"])
		}
	}
}

// With a cut-off page that used one attempt alongside one that used them all,
// the report gives the most any missed page used.
//
// @spec ACQ-FAIL-004, ACQ-FAIL-012
func TestMissedPageReportGivesTheMostAttempts(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*20, func(page, _ int) int {
		if page == 4 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	// In the batch of pages 3 and 4, page 3 hangs until the deadline, so it is
	// missed after one attempt, while page 4 fails all of its attempts first.
	// Page 3 is listed first, so the report cannot just read the first entry.
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "3" {
			<-r.Context().Done()
			return
		}
		srv.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(hang.Close)

	rec := &logRecorder{}
	m := recordingMonitor(hang.URL, rec)
	m.pageWorkers = 2
	m.crawlTimeout = testDeadline
	// Two addresses per batch regardless of the pool, so pages 3 and 4 share one.
	m.draw = direct(hang)

	watchUntil(t, m, func() bool {
		pages, _ := seen.snapshot()
		return countRequests(pages, 1) >= 2
	})

	reports := withMessage(rec.records(t), "crawl missed pages")
	if len(reports) == 0 {
		t.Fatal("no missed-page report")
	}
	if reports[0]["attempts"] != float64(pageAttempts) {
		t.Errorf("report gives %v attempts, want %d — the most any missed page used", reports[0]["attempts"], pageAttempts)
	}
}

// A crawl ended by the deadline succeeded: it ends a run of failures.
//
// @spec ACQ-FAIL-017
func TestDeadlineEndedCrawlEndsAFailureRun(t *testing.T) {
	var mu sync.Mutex
	page1Calls := 0
	srv, seen, _ := hangingShop(t, pageSize*20, func(page int) bool {
		if page == 1 {
			mu.Lock()
			page1Calls++
			n := page1Calls
			mu.Unlock()
			// Crawl 1's page one hangs to the deadline, which cuts it off after
			// one attempt and fails the crawl. Every later crawl reads pages
			// one and two and is cut off in the batch after.
			return n == 1
		}
		return page >= 3
	})
	rec := &logRecorder{}
	m := recordingMonitor(srv.URL, rec)
	m.pageWorkers = 2
	m.crawlTimeout = testDeadline

	watchUntil(t, m, func() bool {
		pages, _ := seen.snapshot()
		return countRequests(pages, 1) >= 4
	})

	var got []string
	for _, r := range rec.records(t) {
		switch r["msg"] {
		case "fetch failed, retrying next cycle":
			got = append(got, "failed:"+strconv.Itoa(intField(t, r, "consecutive_failures")))
		case "fetch recovered":
			got = append(got, "recovered:"+strconv.Itoa(intField(t, r, "after_failures")))
		}
	}
	if want := []string{"failed:1", "recovered:1"}; !slices.Equal(got, want) {
		t.Errorf("poll loop reported %v, want %v — deadline-ended crawls succeed", got, want)
	}
}

// A baseline that stopped at the deadline is incomplete even with nothing
// missed, so it is refused.
//
// @spec ACQ-FAIL-022
func TestBaselineRejectsACrawlThatReachedTheDeadline(t *testing.T) {
	srv, _, _ := hangingShop(t, pageSize*20, func(int) bool { return false })
	pauseBeforeBatch(t, 3, 2*testDeadline)

	m := recordingMonitor(srv.URL, &logRecorder{})
	m.pageWorkers = 2
	m.crawlTimeout = testDeadline

	if err := m.InitializeVariants(context.Background()); err == nil {
		t.Fatal("a baseline crawl that reached its deadline should fail")
	}
	if len(m.VariantMap) != 0 {
		t.Errorf("a failed baseline recorded %d variants; none should be recorded", len(m.VariantMap))
	}
}

// Shutdown and the deadline at once: shutdown wins, and nothing is examined.
//
// @spec ACQ-FAIL-018
func TestShutdownTakesPrecedenceOverTheDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, _, _ := hangingShop(t, pageSize*5, func(int) bool { return false })

	// Between batches, let the deadline pass and then begin shutting down, so
	// both have happened before the crawl looks — the deadline first.
	beforeBatch = func(start int) {
		if start == 3 {
			time.Sleep(2 * testDeadline)
			cancel()
		}
	}
	t.Cleanup(func() { beforeBatch = nil })

	notifier := &refusingNotifier{}
	m := recordingMonitor(srv.URL, &logRecorder{})
	m.notify = notifier
	m.pageWorkers = 2
	m.crawlTimeout = testDeadline
	for i := range pageSize {
		m.VariantMap[int64(i*10+1)] = false
	}

	if err := m.StartWatching(ctx, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("StartWatching returned %v, want the cancellation", err)
	}
	if n := notifier.count(); n != 0 {
		t.Errorf("%d events reported during shutdown; want none", n)
	}
}
