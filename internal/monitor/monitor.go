package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/chewycrunch/shopify-monitor/internal/proxy"
	"github.com/chewycrunch/shopify-monitor/internal/utils"
)

// A Notifier accepts a detected change for delivery. It is declared here, where
// it is consumed, so this package needs nothing from the one that delivers.
//
// Send returns whether the event was accepted, not whether it arrived.
type Notifier interface {
	Send(ctx context.Context, e utils.Event) error
}

type Monitor struct {
	Url        string
	VariantMap map[int64]bool

	notify      Notifier
	proxyBroker *proxy.ProxyManager
	pageWorkers int
	maxProducts int
	// crawlTimeout bounds one crawl, not the wait between crawls. Zero means
	// no deadline; configuration never supplies zero.
	crawlTimeout time.Duration
	log          *slog.Logger

	// draw replaces the pool as the source of addresses when set. Tests use it
	// to script availability; it is nil otherwise.
	draw Draw
}

// Every request carries a deadline: a hung proxy would otherwise park a crawl
// goroutine forever, and the poll loop behind it with it.
const requestTimeout = 20 * time.Second

// normalizeBaseURL trims whitespace and trailing slashes, which the request
// path is concatenated onto.
func normalizeBaseURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

// EffectiveWidth is how many pages a crawl may fetch at once, given the
// configured width and the size of the proxy pool.
//
// Rotation wraps, so a batch wider than the pool sends two of its requests
// through one address at once — the pattern rotation exists to prevent. With no
// proxies every request already leaves from one address, so the crawl goes one
// page at a time.
//
// @spec ACQ-PROXY-003, ACQ-PROXY-004
func EffectiveWidth(configured, poolSize int) int {
	width := configured
	if poolSize == 0 {
		width = 1
	} else if poolSize < width {
		width = poolSize
	}
	return max(width, 1)
}

// NewMonitor builds a monitor for one store, reporting its changes to notify.
//
// The page width is settled here, once, because the pool is loaded before any
// monitor is built and never changes afterwards. Reloading proxies at runtime
// would have to revisit this.
func NewMonitor(url string, notify Notifier, pb *proxy.ProxyManager, pageWorkers, maxProducts int, crawlTimeout time.Duration) *Monitor {
	url = normalizeBaseURL(url)
	pageWorkers = EffectiveWidth(pageWorkers, pb.Size())

	// Bound once here so every line this monitor logs carries its site.
	log := slog.Default().With("site", url)
	log.Info("creating monitor")
	return &Monitor{Url: url, VariantMap: make(map[int64]bool), notify: notify, proxyBroker: pb, pageWorkers: pageWorkers, maxProducts: maxProducts, crawlTimeout: crawlTimeout, log: log}
}

// crawl reads the catalogue once, under this monitor's crawl deadline.
//
// The deadline is a context of its own, layered on ctx, so the crawl can tell
// the two apart: its own deadline passing means the store is slow, while ctx
// ending means the process is stopping.
//
// @spec ACQ-FAIL-002
func (m *Monitor) crawl(ctx context.Context) (Crawl, error) {
	if m.crawlTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, m.crawlTimeout)
		defer cancel()
	}
	return FetchAllProducts(ctx, m.Url, m.leases, m.pageWorkers, m.maxProducts)
}

// InitializeVariants establishes the store's baseline from one complete crawl.
//
// A crawl with missed pages is refused here although a watch crawl accepts it:
// every variant absent from the baseline reads as newly listed on the next
// cycle, so one missing page would report a page of false arrivals. A crawl
// that stopped at its deadline is refused for the same reason even when
// nothing was in flight to miss: the pages it never reached are absent too.
//
// A crawl with no address even for its first page returns ErrNoAddress, which
// the caller treats as a skip rather than a failure.
//
// @spec ACQ-FAIL-006, ACQ-FAIL-022, ACQ-REST-009, ACQ-REST-010
func (m *Monitor) InitializeVariants(ctx context.Context) error {
	m.log.Info("initializing variants")
	crawl, err := m.crawl(ctx)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if crawl.DeadlineReached {
		return fmt.Errorf("baseline crawl reached its %v deadline after page %d", m.crawlTimeout, crawl.LastPage)
	}
	// Not ErrNoAddress: this crawl began, so stopping short is a failure, and
	// the startup loop must not mistake it for a skip.
	if crawl.NoAddress {
		return fmt.Errorf("baseline crawl stopped after page %d: every address is resting", crawl.LastPage)
	}
	if len(crawl.Missed) > 0 {
		return fmt.Errorf("baseline crawl missed %d pages %v: %w",
			len(crawl.Missed), missedPageNumbers(crawl.Missed), crawl.Missed[0].Err)
	}

	m.log.Info("initialized variants", "count", m.recordBaseline(crawl.Products))

	return nil
}

// sleepCtx waits for d and reports whether it completed. A false return means
// ctx was cancelled, which is the caller's signal to stop.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// mostAttempts is the greatest number of attempts any missed page used. A page
// cut off by the crawl deadline may have used fewer than the others.
func mostAttempts(missed []MissedPage) int {
	most := 0
	for _, p := range missed {
		most = max(most, p.Attempts)
	}
	return most
}

func missedPageNumbers(missed []MissedPage) []int {
	pages := make([]int, len(missed))
	for i, p := range missed {
		pages[i] = p.Page
	}
	return pages
}

// StartWatching polls the store until ctx is cancelled.
//
// A crawl that missed pages, or stopped at its deadline, still succeeded: it
// ends a run of failures rather than extending one, and its gaps are reported
// once, on their own lines.
//
// A crawl that could not begin because every address is resting is skipped:
// the store is fine, the process is resting, and counting it as a failure would
// report one for every store on every cycle until the rest ends.
//
// @spec ACQ-FAIL-004, ACQ-FAIL-017, ACQ-FAIL-018, ACQ-FAIL-020, ACQ-REST-009, ACQ-REST-013
func (m *Monitor) StartWatching(ctx context.Context, duration time.Duration) error {
	if !sleepCtx(ctx, duration) {
		return ctx.Err()
	}

	// A fetch failure is routine, not terminal: proxies time out, stores rate
	// limit, DNS blips. Returning here would retire this site for the life of
	// the process, and once every site has retired the program exits — so one
	// slow proxy used to take down the whole monitor. Each cycle rotates to the
	// next proxy, so retrying is usually enough to recover on its own.
	failures := 0

	for {
		// Debug, not info: this fires every cycle for every site, so at a 5s
		// delay it is the overwhelming majority of the log and says nothing
		// beyond "still alive". The events below are what is worth reading.
		m.log.Debug("refreshing")
		crawl, err := m.crawl(ctx)
		if err != nil {
			// Give up only if the context is done — that is a real shutdown.
			if ctx.Err() != nil {
				return ctx.Err()
			}

			if errors.Is(err, ErrNoAddress) {
				m.log.Debug("crawl skipped, no address available")
				if !sleepCtx(ctx, duration) {
					return ctx.Err()
				}
				continue
			}

			failures++
			m.log.Warn("fetch failed, retrying next cycle",
				"err", err,
				"consecutive_failures", failures,
			)

			if !sleepCtx(ctx, duration) {
				return ctx.Err()
			}
			continue
		}

		// The deadline and shutdown can both have fired by the time the crawl
		// returns. Shutdown wins: nothing will act on what was read.
		if err := ctx.Err(); err != nil {
			return err
		}

		if failures > 0 {
			m.log.Info("fetch recovered", "after_failures", failures)
			failures = 0
		}

		if len(crawl.Missed) > 0 {
			m.log.Warn("crawl missed pages",
				"missed", len(crawl.Missed),
				"pages", missedPageNumbers(crawl.Missed),
				"attempts", mostAttempts(crawl.Missed),
			)
			for _, p := range crawl.Missed {
				m.log.Debug("missed page", "page", p.Page, "attempts", p.Attempts, "err", p.Err)
			}
		}
		if crawl.NoAddress {
			m.log.Warn("crawl stopped, no address available",
				"last_page", crawl.LastPage,
			)
		}
		if crawl.DeadlineReached {
			m.log.Warn("crawl reached deadline",
				"deadline", m.crawlTimeout,
				"last_page", crawl.LastPage,
			)
		}

		for _, event := range m.detectChanges(crawl.Products) {
			m.report(ctx, event)
		}

		if !sleepCtx(ctx, duration) {
			return ctx.Err()
		}
	}
}

// report announces a detected change, to the log and to the store's webhooks.
//
// A destination that will not take the event is logged and stepped over. This
// store keeps polling either way: a monitor that stopped watching because its
// alerts had nowhere to go would also stop producing the logs that are the only
// remaining evidence of what it saw.
//
// @spec DET-EVENT-006, NOTIFY-QUEUE-005, NOTIFY-FAIL-007
func (m *Monitor) report(ctx context.Context, e Event) {
	switch e.Kind {
	case NewVariant:
		m.log.Info("new variant",
			"product", e.Product.Title,
			"variant", e.Variant.Title,
			"variant_id", e.Variant.ID,
			"handle", e.Product.Handle,
		)
	case Restock:
		m.log.Info("restock",
			"product", e.Product.Title,
			"variant", e.Variant.Title,
			"variant_id", e.Variant.ID,
			"handle", e.Product.Handle,
		)
	}

	if m.notify == nil {
		return
	}
	if err := m.notify.Send(ctx, e); err != nil {
		m.log.Warn("alert was not accepted for delivery",
			"err", err,
			"variant_id", e.Variant.ID,
		)
	}
}

// leases draws up to n addresses for one batch of requests, each with a client
// that sends through it and a way to rest it after a 429.
//
// It returns clients rather than assigning one to the Monitor because a crawl
// fetches its pages concurrently: sharing a mutable client field across those
// goroutines would be a data race, and they each want a different address
// anyway. Safe for concurrent use — the pool holds a mutex.
//
// @spec ACQ-REST-001
func (m *Monitor) leases(n int) []Lease {
	if m.draw != nil {
		return m.draw(n)
	}

	addrs := m.proxyBroker.Draw(n)
	out := make([]Lease, len(addrs))
	for i, a := range addrs {
		out[i] = Lease{
			Client: m.clientFor(a),
			// The address drawn is what rests, even when its entry was
			// unusable and the request left directly.
			Rest: func() { m.proxyBroker.Rest(a) },
		}
	}
	return out
}

// clientFor returns a client that sends through a, or a direct one if a is the
// local address or its proxy cannot be used.
//
// The local address goes direct without a word: running without proxies is
// announced once at startup, and saying it again here would be a line for every
// page of every crawl. An unusable proxy is a fault in the file and is reported
// each time.
//
// @spec ACQ-PROXY-005, ACQ-PROXY-006
func (m *Monitor) clientFor(a proxy.Address) *http.Client {
	p, ok := a.Proxy()
	if !ok {
		return &http.Client{Timeout: requestTimeout}
	}

	raw := p.Stringify()
	proxyURL, err := url.Parse(raw)
	if raw == "" || err != nil {
		m.log.Warn("failed to parse proxy url, using local client", "proxy", a.String(), "err", err)
		return &http.Client{Timeout: requestTimeout}
	}

	return &http.Client{
		Timeout:   requestTimeout,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
	}
}

// errPastPageLimit reports that a page lies beyond what the endpoint will
// paginate to. Shopify answers such a request with 400, which is otherwise
// indistinguishable from a malformed one — the difference is that this only
// counts as the end of the catalogue on a page after the first.
var errPastPageLimit = errors.New("beyond the endpoint's pagination limit")

// errRateLimited reports a 429: the address the request left from is being
// penalised, across every Shopify store.
var errRateLimited = errors.New("rate limited")

// ErrNoAddress reports that a crawl could not begin because every address is
// resting. It is a skip, not a failure: nothing was asked of the store.
var ErrNoAddress = errors.New("no address available: every address is resting")

// errNoAddressForRetry reports a page that failed and had no address to try
// again through. It is an ordinary page failure, deliberately not ErrNoAddress.
var errNoAddressForRetry = errors.New("no address available for another attempt")

// A Lease is one address drawn for one request: a client that sends through it,
// and a way to rest it if the request is answered with 429.
type Lease struct {
	Client *http.Client
	Rest   func()
}

// Draw hands out up to n leases on distinct available addresses — fewer, or
// none, when fewer are available.
type Draw func(n int) []Lease

// pageAttempts is how many times a single page is tried before the crawl gives
// up on it. Each attempt draws a fresh proxy, so a retry is a different address
// rather than the same one twice — which is what makes it worth doing at all.
//
// Kept small: the alternative to retrying a page is re-running the whole crawl,
// and on a large catalogue that is a hundred requests re-rolled to recover one.
const pageAttempts = 3

// Shopify's ceiling for this endpoint. Omitting it defaults to 30, which caps a
// monitor at the newest 30 products: ordering is by published_at, and a stock
// change does not move a product, so restocks below that line are never seen.
const pageSize = 250

// A MissedPage is a page the crawl could not read after every permitted attempt.
type MissedPage struct {
	Page     int
	Attempts int
	Err      error // the last attempt's
}

// A Crawl is what one walk of a catalogue read: its products in page order, and
// the pages it had to skip.
//
// A crawl does not know whether it is a baseline. Its paging is the same either
// way; whether a gap is acceptable is for the caller, which knows what it asked
// for.
type Crawl struct {
	Products []utils.Product
	Missed   []MissedPage

	// DeadlineReached records that the crawl stopped at its deadline rather
	// than at the end of the catalogue, so pages past LastPage went unread.
	DeadlineReached bool
	// NoAddress records that the crawl stopped because no address was
	// available for its next batch, so pages past LastPage went unread.
	NoAddress bool
	// LastPage is the highest-numbered page read.
	LastPage int
}

// beforeBatch, when set, runs before each batch is issued, given the batch's
// first page. Tests use it to place a deadline exactly between two batches;
// it is nil otherwise.
var beforeBatch func(start int)

// FetchAllProducts walks the catalogue, newest first, up to maxProducts.
//
// maxProducts of zero means the whole catalogue. Otherwise the crawl stops once
// it holds that many, and returns exactly that many — the cap counts products
// rather than pages so it means the same thing whatever the page size is, and
// so an operator setting it never has to know what the page size is.
//
// Pages go out in concurrent batches. Two reasons beyond speed: each request
// leaves through a different proxy, so Shopify sees one request per address
// rather than a dozen from one (which it answers with 429); and the catalogue is
// ordered by published_at, so a product published mid-crawl shifts everything
// down a slot and can slip across a page boundary already passed. A crawl that
// takes one second instead of seven has far less room for that.
//
// A page that fails every attempt is skipped rather than failing the crawl, and
// recorded in Missed: the pages already read were paid for out of the rate-limit
// budget, and the unread region is simply not examined this cycle. Three things
// cannot be skipped. The first page anchors the walk and is the only evidence
// the store is there at all, so losing it fails the crawl. A batch in which
// every page fails means the store has stopped answering, and since that
// produces neither a short page nor the ceiling, it ends the walk. And a
// cancelled context is shutdown, not a gap, so it fails the crawl.
//
// A context whose deadline passes is the crawl deadline, which is different:
// the store is slow, not the process stopping. The crawl ends with what it has
// read, counting the cut-off batch's unfinished pages as missed and setting
// DeadlineReached. Pages beyond that batch are not counted: on an uncapped
// crawl there is no knowing how many there were.
//
// Addresses come from draw: one per page for a batch, drawn together, and one
// more for each retry. A batch is narrowed to the addresses available, and the
// walk advances by the pages actually issued. With none available for a batch
// after page one the crawl ends with what it has; with none for page one it
// returns ErrNoAddress. A 429 rests the address that drew it. draw must be safe
// to call concurrently.
//
// @spec ACQ-PAGE-001, ACQ-PAGE-002, ACQ-PAGE-003, ACQ-PAGE-004, ACQ-PAGE-007, ACQ-DEPTH-001, ACQ-DEPTH-002, ACQ-DEPTH-003, ACQ-DEPTH-004
// @spec ACQ-FAIL-003, ACQ-FAIL-014, ACQ-FAIL-015, ACQ-FAIL-016, ACQ-FAIL-018
// @spec ACQ-FAIL-002, ACQ-FAIL-019, ACQ-FAIL-021
// @spec ACQ-REST-001, ACQ-REST-005, ACQ-REST-006, ACQ-REST-007, ACQ-REST-008, ACQ-REST-009
func FetchAllProducts(ctx context.Context, shopifyBaseUrl string, draw Draw, concurrency, maxProducts int) (Crawl, error) {
	if concurrency < 1 {
		concurrency = 1
	}

	// A cap makes the page count knowable before the first request, so a capped
	// crawl asks for exactly the pages it needs. Uncapped, the count is unknown
	// — Shopify reports no total — so the batch speculates a page ahead and
	// stops on the first short page, paying a few empty responses for it.
	lastPage := 0
	if maxProducts > 0 {
		lastPage = (maxProducts + pageSize - 1) / pageSize
	}

	var crawl Crawl
	done := func() (Crawl, error) {
		crawl.Products = truncate(crawl.Products, maxProducts)
		return crawl, nil
	}

	var width int
	for start := 1; lastPage == 0 || start <= lastPage; start += width {
		width = concurrency
		if lastPage > 0 && start+width-1 > lastPage {
			width = lastPage - start + 1
		}

		if beforeBatch != nil {
			beforeBatch(start)
		}
		// A deadline that passed between batches stops the walk with nothing
		// in flight to miss. Before page one there is nothing to stand on.
		if err := ctx.Err(); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) || start == 1 {
				return Crawl{}, err
			}
			crawl.DeadlineReached = true
			return done()
		}

		leases := draw(width)
		if len(leases) == 0 {
			if start == 1 {
				return Crawl{}, ErrNoAddress
			}
			crawl.NoAddress = true
			return done()
		}
		// Narrowed to the addresses available; the walk advances by this.
		width = len(leases)

		pages := make([][]utils.Product, width)
		errs := make([]error, width)
		attempts := make([]int, width)

		var wg sync.WaitGroup
		for i := range width {
			wg.Add(1)
			go func() {
				defer wg.Done()
				page := start + i

				lease := leases[i]
				for attempts[i] = 1; ; attempts[i]++ {
					products, err := FetchProductPage(ctx, shopifyBaseUrl, page, lease.Client)
					if err == nil {
						pages[i] = products
						return
					}
					if errors.Is(err, errRateLimited) {
						lease.Rest()
					}
					// The pagination ceiling is an answer, not a failure; asking
					// again through another proxy gets the same 400.
					if errors.Is(err, errPastPageLimit) || ctx.Err() != nil {
						errs[i] = fmt.Errorf("page %d: %w", page, err)
						return
					}
					if attempts[i] == pageAttempts {
						errs[i] = fmt.Errorf("page %d after %d attempts: %w", page, pageAttempts, err)
						return
					}

					next := draw(1)
					if len(next) == 0 {
						errs[i] = fmt.Errorf("page %d after %d attempts: %w (last: %w)", page, attempts[i], errNoAddressForRetry, err)
						return
					}
					lease = next[0]
				}
			}()
		}
		wg.Wait()

		// Requests cut off by shutdown look like failed pages. They are not a
		// gap in the catalogue, and half a catalogue must not reach detection
		// as though it were a crawl. Requests cut off by the deadline are
		// gaps: the batch is walked as usual and then the crawl ends.
		if err := ctx.Err(); err != nil {
			if !errors.Is(err, context.DeadlineExceeded) {
				return Crawl{}, err
			}
			crawl.DeadlineReached = true
		}

		// Walked in page order, so the result matches a sequential crawl and a
		// batch that ends the walk still keeps the pages before the one that
		// ended it. Failures are held until the walk passes them: one numbered
		// after a short page lies beyond the catalogue and is not a gap.
		var missed []MissedPage
		for i := range width {
			page := start + i

			if err := errs[i]; err != nil {
				// Page one is the only evidence the store is there at all. A
				// 400 on it is a bad request, not the pagination ceiling.
				if page == 1 {
					return Crawl{}, err
				}
				// Past the endpoint's pagination limit is the end of what can
				// be read, not a failure.
				if errors.Is(err, errPastPageLimit) {
					crawl.Missed = append(crawl.Missed, missed...)
					return done()
				}
				missed = append(missed, MissedPage{Page: page, Attempts: attempts[i], Err: err})
				continue
			}

			crawl.Products = append(crawl.Products, pages[i]...)
			crawl.LastPage = page

			// A short page is the last one. Anything fetched past it in this
			// batch is beyond the end of the catalogue.
			if len(pages[i]) < pageSize {
				crawl.Missed = append(crawl.Missed, missed...)
				return done()
			}
		}
		crawl.Missed = append(crawl.Missed, missed...)

		// A store that has stopped answering yields neither a short page nor
		// the ceiling, so an uncapped walk would otherwise go on asking.
		if len(missed) == width || crawl.DeadlineReached {
			return done()
		}
	}

	return done()
}

// truncate applies a product cap. The cap is enforced here rather than by
// asking for a smaller final page, because a page number addresses an offset of
// page size times page index: changing the size mid-crawl would skip or repeat
// products.
func truncate(products []utils.Product, maxProducts int) []utils.Product {
	if maxProducts > 0 && len(products) > maxProducts {
		return products[:maxProducts]
	}
	return products
}

func FetchProductPage(ctx context.Context, shopifyBaseUrl string, page int, client *http.Client) ([]utils.Product, error) {
	url := fmt.Sprintf("%s/products.json?limit=%d&page=%d", shopifyBaseUrl, pageSize, page)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}

	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("%w: %s", errRateLimited, resp.Status)
	}
	if resp.StatusCode == http.StatusBadRequest {
		return nil, errPastPageLimit
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to fetch product data: %s", resp.Status)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var productsResponse utils.ProductsResponse
	err = json.Unmarshal(body, &productsResponse)
	if err != nil {
		return nil, err
	}

	return productsResponse.Products, nil
}
