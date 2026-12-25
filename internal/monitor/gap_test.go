package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/chewycrunch/shopify-monitor/internal/proxy"
)

// scriptedShop serves a catalogue of `total` products the way fakeShop does,
// except that status may answer a request with an HTTP status of its own
// instead. It is told the page requested and how many requests for page one
// have arrived so far, counting this one — which, with page one always the
// first request of a crawl, is how a test tells crawls apart. A status of zero
// serves the page normally.
func scriptedShop(t *testing.T, total int, status func(page, page1Calls int) int) (*httptest.Server, *pageLog) {
	t.Helper()
	seen := &pageLog{}

	var mu sync.Mutex
	page1Calls := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page := 1
		if v, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && v > 0 {
			page = v
		}
		seen.add(page, pageSize)

		mu.Lock()
		if page == 1 {
			page1Calls++
		}
		calls := page1Calls
		mu.Unlock()

		if code := status(page, calls); code != 0 {
			w.WriteHeader(code)
			return
		}
		writeCataloguePage(t, w, page, total)
	}))
	t.Cleanup(srv.Close)

	return srv, seen
}

// writeCataloguePage answers with page `page` of a `total`-product catalogue.
// Product i has id i and one variant, id i*10+1, available.
func writeCataloguePage(t *testing.T, w http.ResponseWriter, page, total int) {
	t.Helper()
	start := (page - 1) * pageSize
	end := min(start+pageSize, total)

	products := []map[string]any{}
	for i := start; i < end; i++ {
		products = append(products, map[string]any{
			"id": i, "title": "p", "handle": "p",
			"variants": []map[string]any{{"id": i*10 + 1, "title": "S", "available": true}},
		})
	}
	w.Header().Set("Content-Type", "application/json")
	// The only way this fails is a client that hung up, which the poll-loop
	// tests do on purpose when they stop watching mid-request.
	if err := json.NewEncoder(w).Encode(map[string]any{"products": products}); err != nil {
		return
	}
}

func missedPages(c Crawl) []int {
	pages := make([]int, 0, len(c.Missed))
	for _, m := range c.Missed {
		pages = append(pages, m.Page)
	}
	return pages
}

func countRequests(pages []int, page int) int {
	n := 0
	for _, p := range pages {
		if p == page {
			n++
		}
	}
	return n
}

// direct draws as many addresses as asked for, all sending straight to srv,
// and none of which ever rests.
func direct(srv *httptest.Server) Draw {
	return func(n int) []Lease {
		leases := make([]Lease, n)
		for i := range leases {
			leases[i] = Lease{Client: srv.Client(), Rest: func() {}}
		}
		return leases
	}
}

// One failed page costs that page, not the crawl: the pages either side of it
// are kept, in order.
//
// @spec ACQ-FAIL-003
func TestFetchAllProductsSkipsAFailedPage(t *testing.T) {
	total := pageSize*3 + 10
	srv, _ := scriptedShop(t, total, func(page, _ int) int {
		if page == 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 2, 0)
	if err != nil {
		t.Fatalf("a failed page after the first should not fail the crawl: %v", err)
	}

	if got := missedPages(crawl); !slices.Equal(got, []int{2}) {
		t.Errorf("missed pages %v, want [2]", got)
	}
	if want := total - pageSize; len(crawl.Products) != want {
		t.Fatalf("got %d products, want %d — every page but the failed one", len(crawl.Products), want)
	}
	for i, p := range crawl.Products {
		want := int64(i)
		if i >= pageSize {
			want = int64(i + pageSize)
		}
		if p.ID != want {
			t.Fatalf("product at index %d has id %d, want %d — order not preserved around the gap", i, p.ID, want)
		}
	}
}

// If the page that fails is the catalogue's last, nothing tells the crawl it
// was; it reads on, finds the empty page past it, and stops there.
//
// @spec ACQ-FAIL-003
func TestFetchAllProductsEndsAfterAMissedFinalPage(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*2+10, func(page, _ int) int {
		if page == 3 {
			return http.StatusServiceUnavailable
		}
		return 0
	})

	// Width 2, so page 3 shares its batch with page 4: a lone failed page in a
	// batch of one would be a wholly failed batch, which ends the walk instead.
	crawl, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 2, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := missedPages(crawl); !slices.Equal(got, []int{3}) {
		t.Errorf("missed pages %v, want [3]", got)
	}
	if len(crawl.Products) != pageSize*2 {
		t.Errorf("got %d products, want %d", len(crawl.Products), pageSize*2)
	}

	pages, _ := seen.snapshot()
	if slices.Max(pages) != 4 {
		t.Errorf("highest page requested was %d; the walk should end on the empty page 4", slices.Max(pages))
	}
}

// A page read in the same batch as the short page, but numbered after it, lies
// past the end of the catalogue. Its failure is not a gap.
//
// @spec ACQ-FAIL-003, ACQ-PAGE-003
func TestFetchAllProductsDisregardsFailuresPastTheFinalPage(t *testing.T) {
	srv, _ := scriptedShop(t, pageSize+10, func(page, _ int) int {
		if page == 3 {
			return http.StatusServiceUnavailable
		}
		return 0
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 4, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(crawl.Missed) != 0 {
		t.Errorf("missed pages %v; page 3 lies past the short page 2 and is not a gap", missedPages(crawl))
	}
	if len(crawl.Products) != pageSize+10 {
		t.Errorf("got %d products, want %d", len(crawl.Products), pageSize+10)
	}
}

// The pagination ceiling still ends the crawl when pages before it were missed.
//
// @spec ACQ-FAIL-003, ACQ-PAGE-008
func TestFetchAllProductsKeepsMissedPagesBeforeTheCeiling(t *testing.T) {
	srv, _ := scriptedShop(t, pageSize*10, func(page, _ int) int {
		switch {
		case page == 2:
			return http.StatusServiceUnavailable
		case page >= 3:
			return http.StatusBadRequest
		}
		return 0
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 3, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := missedPages(crawl); !slices.Equal(got, []int{2}) {
		t.Errorf("missed pages %v, want [2]", got)
	}
	if len(crawl.Products) != pageSize {
		t.Errorf("got %d products, want %d", len(crawl.Products), pageSize)
	}
}

// A missed page has used every attempt, and says how many that was.
//
// @spec ACQ-FAIL-012
func TestFetchAllProductsRecordsAttemptsForAMissedPage(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*2+10, func(page, _ int) int {
		if page == 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 1, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(crawl.Missed) != 1 {
		t.Fatalf("missed pages %v, want [2]", missedPages(crawl))
	}
	if crawl.Missed[0].Attempts != pageAttempts {
		t.Errorf("missed page records %d attempts, want %d", crawl.Missed[0].Attempts, pageAttempts)
	}
	if crawl.Missed[0].Err == nil {
		t.Error("missed page carries no error to explain it")
	}

	pages, _ := seen.snapshot()
	if n := countRequests(pages, 2); n != pageAttempts {
		t.Errorf("page 2 requested %d times, want %d", n, pageAttempts)
	}
}

// Only the first page is indispensable: a failure there fails the crawl even
// though every later page would have answered.
//
// @spec ACQ-FAIL-014
func TestFetchAllProductsFailsWhenOnlyTheFirstPageFails(t *testing.T) {
	srv, _ := scriptedShop(t, pageSize*3, func(page, _ int) int {
		if page == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	})

	if _, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 3, 0); err == nil {
		t.Fatal("a failed first page should fail the crawl")
	}
}

// A store that stops answering mid-walk produces no short page and no ceiling.
// The first batch that fails outright ends the crawl, keeping what came before.
//
// @spec ACQ-FAIL-015
func TestFetchAllProductsEndsAtAWhollyFailedBatch(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*20, func(page, _ int) int {
		if page >= 3 {
			return http.StatusServiceUnavailable
		}
		return 0
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 2, 0)
	if err != nil {
		t.Fatalf("a wholly failed batch after the first should end the crawl, not fail it: %v", err)
	}
	if len(crawl.Products) != pageSize*2 {
		t.Errorf("got %d products, want %d — the pages before the failed batch", len(crawl.Products), pageSize*2)
	}
	if got := missedPages(crawl); !slices.Equal(got, []int{3, 4}) {
		t.Errorf("missed pages %v, want [3 4] — every page of the failed batch", got)
	}

	pages, _ := seen.snapshot()
	if slices.Max(pages) != 4 {
		t.Errorf("highest page requested was %d; nothing past the failed batch should be asked for", slices.Max(pages))
	}
}

// A partly failed batch is not a wholly failed one: the walk goes on past it.
//
// @spec ACQ-FAIL-015
func TestFetchAllProductsContinuesPastAPartlyFailedBatch(t *testing.T) {
	srv, _ := scriptedShop(t, pageSize*5+10, func(page, _ int) int {
		if page == 3 {
			return http.StatusServiceUnavailable
		}
		return 0
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 2, 0)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if want := pageSize*4 + 10; len(crawl.Products) != want {
		t.Errorf("got %d products, want %d", len(crawl.Products), want)
	}
	if got := missedPages(crawl); !slices.Equal(got, []int{3}) {
		t.Errorf("missed pages %v, want [3]", got)
	}
}

// A cap is how deep to look. Missing a page within it does not license reading
// past it to make up the count.
//
// @spec ACQ-FAIL-016
func TestFetchAllProductsDoesNotReadPastTheCapToReplaceAMissedPage(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*20, func(page, _ int) int {
		if page == 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	})

	crawl, err := FetchAllProducts(context.Background(), srv.URL, direct(srv), 5, pageSize*3)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(crawl.Products) != pageSize*2 {
		t.Errorf("got %d products, want %d — the cap's pages less the missed one", len(crawl.Products), pageSize*2)
	}

	pages, _ := seen.snapshot()
	if slices.Max(pages) != 3 {
		t.Errorf("highest page requested was %d; a %d-product cap needs only pages 1–3", slices.Max(pages), pageSize*3)
	}
}

// Requests cancelled by shutdown are not missed pages; the crawl fails.
//
// @spec ACQ-FAIL-018
func TestFetchAllProductsFailsWhenCancelledMidCrawl(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			writeCataloguePage(t, w, 1, pageSize*5)
			return
		}
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	_, err := FetchAllProducts(ctx, srv.URL, direct(srv), 1, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("crawl cut short by shutdown returned %v, want the cancellation", err)
	}
}

// --- The store's poll loop -------------------------------------------------

// logRecorder captures a monitor's log as parsed JSON records.
type logRecorder struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logRecorder) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logRecorder) records(t *testing.T) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()

	var out []map[string]any
	dec := json.NewDecoder(bytes.NewReader(l.buf.Bytes()))
	for dec.More() {
		var r map[string]any
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("decode log record: %v", err)
		}
		out = append(out, r)
	}
	return out
}

// intField reads a numeric field from a decoded JSON log record.
func intField(t *testing.T, r map[string]any, key string) int {
	t.Helper()
	v, ok := r[key].(float64)
	if !ok {
		t.Fatalf("log record %v: field %q is %T, want a number", r["msg"], key, r[key])
	}
	return int(v)
}

func withMessage(records []map[string]any, msg string) []map[string]any {
	var out []map[string]any
	for _, r := range records {
		if r["msg"] == msg {
			out = append(out, r)
		}
	}
	return out
}

func recordingMonitor(url string, rec *logRecorder) *Monitor {
	return &Monitor{
		Url:         url,
		VariantMap:  map[int64]bool{},
		proxyBroker: proxy.NewProxyManager(1),
		pageWorkers: 1,
		log:         slog.New(slog.NewJSONHandler(rec, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
}

// watchUntil runs StartWatching until done reports true, then stops it.
func watchUntil(t *testing.T, m *Monitor, done func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	result := make(chan error, 1)
	go func() { result <- m.StartWatching(ctx, time.Millisecond) }()

	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("timed out waiting for the watch loop (it ended with %v)", <-result)
		}
		time.Sleep(2 * time.Millisecond)
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("stopped watching with %v, want the cancellation", err)
	}
}

// The baseline must be whole: a variant missing from it reads as new on the
// next cycle, so one gap at startup would report a page of false arrivals.
//
// @spec ACQ-FAIL-006
func TestBaselineRejectsACrawlWithMissedPages(t *testing.T) {
	srv, _ := scriptedShop(t, pageSize*2+10, func(page, _ int) int {
		if page == 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	m := recordingMonitor(srv.URL, &logRecorder{})

	if err := m.InitializeVariants(context.Background()); err == nil {
		t.Fatal("a baseline crawl that missed a page should fail")
	}
	if len(m.VariantMap) != 0 {
		t.Errorf("a failed baseline recorded %d variants; none should be recorded", len(m.VariantMap))
	}
}

// Every watch crawl that misses pages says so once, naming them.
//
// @spec ACQ-FAIL-004
func TestWatchCrawlReportsMissedPagesOncePerCrawl(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize*2+10, func(page, _ int) int {
		if page == 2 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	rec := &logRecorder{}
	m := recordingMonitor(srv.URL, rec)

	// Three page-one requests have begun three crawls, so at least two have
	// finished.
	watchUntil(t, m, func() bool {
		pages, _ := seen.snapshot()
		return countRequests(pages, 1) >= 3
	})

	pages, _ := seen.snapshot()
	crawls := countRequests(pages, 1)
	reports := withMessage(rec.records(t), "crawl missed pages")

	if len(reports) < 2 || len(reports) > crawls {
		t.Fatalf("%d missed-page reports across %d crawls; want one per finished crawl", len(reports), crawls)
	}
	for _, r := range reports {
		if r["level"] != "WARN" {
			t.Errorf("missed-page report at level %v, want WARN", r["level"])
		}
		if r["missed"] != float64(1) {
			t.Errorf("report says %v pages missed, want 1", r["missed"])
		}
		got, ok := r["pages"].([]any)
		if !ok {
			t.Errorf("report's pages field is %T, want a list", r["pages"])
		}
		if len(got) != 1 || got[0] != float64(2) {
			t.Errorf("report names pages %v, want [2]", r["pages"])
		}
		if r["attempts"] != float64(pageAttempts) {
			t.Errorf("report says %v attempts per page, want %d", r["attempts"], pageAttempts)
		}
	}
}

// A crawl that missed pages still succeeded: it ends a run of failures rather
// than extending it.
//
// Crawl 1 fails on its first page (three attempts: page-one requests 1–3).
// Crawl 2 reads page one (request 4) but misses page two. Crawl 3 fails again
// (requests 5–7). Crawl 4 succeeds whole.
//
// @spec ACQ-FAIL-017, ACQ-FAIL-009, ACQ-FAIL-010
func TestPartialWatchCrawlEndsAFailureRun(t *testing.T) {
	srv, seen := scriptedShop(t, pageSize+10, func(page, calls int) int {
		firstPageFails := calls <= 3 || (calls >= 5 && calls <= 7)
		if page == 1 && firstPageFails {
			return http.StatusServiceUnavailable
		}
		if page == 2 && calls == 4 {
			return http.StatusServiceUnavailable
		}
		return 0
	})
	rec := &logRecorder{}
	m := recordingMonitor(srv.URL, rec)

	// Request 9 begins crawl 5, so crawl 4 has finished.
	watchUntil(t, m, func() bool {
		pages, _ := seen.snapshot()
		return countRequests(pages, 1) >= 9
	})

	var got []string
	for _, r := range rec.records(t) {
		switch r["msg"] {
		case "fetch failed, retrying next cycle":
			got = append(got, "failed:"+strconv.Itoa(intField(t, r, "consecutive_failures")))
		case "fetch recovered":
			got = append(got, "recovered:"+strconv.Itoa(intField(t, r, "after_failures")))
		case "crawl missed pages":
			got = append(got, "missed")
		}
	}

	want := []string{"failed:1", "recovered:1", "missed", "failed:1", "recovered:1"}
	if !slices.Equal(got, want) {
		t.Errorf("poll loop reported %v, want %v", got, want)
	}
}

// A crawl interrupted by shutdown is not examined: half a catalogue read as a
// whole one would report whatever the other half held as absent, and detection
// must never be handed that.
//
// @spec ACQ-FAIL-018
func TestShutdownMidCrawlIsNotExamined(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			writeCataloguePage(t, w, 1, pageSize*5)
			return
		}
		cancel()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	notifier := &refusingNotifier{}
	rec := &logRecorder{}
	m := recordingMonitor(srv.URL, rec)
	m.notify = notifier
	// Page one's variants recorded as sold out: if the cut-short crawl were
	// examined, every one would report as a restock.
	for i := range pageSize {
		m.VariantMap[int64(i*10+1)] = false
	}

	if err := m.StartWatching(ctx, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("StartWatching returned %v, want the cancellation", err)
	}
	if n := notifier.count(); n != 0 {
		t.Errorf("%d events reported from a crawl cut short by shutdown; want none", n)
	}
	if n := len(withMessage(rec.records(t), "crawl missed pages")); n != 0 {
		t.Errorf("shutdown was reported as %d missed-page reports; it is not a gap", n)
	}
	if m.VariantMap[1] {
		t.Error("a crawl cut short by shutdown updated the availability record")
	}
}
