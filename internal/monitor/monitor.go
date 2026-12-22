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
	log         *slog.Logger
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
func NewMonitor(url string, notify Notifier, pb *proxy.ProxyManager, pageWorkers, maxProducts int) *Monitor {
	url = normalizeBaseURL(url)
	pageWorkers = EffectiveWidth(pageWorkers, pb.Size())

	// Bound once here so every line this monitor logs carries its site.
	log := slog.Default().With("site", url)
	log.Info("creating monitor")
	return &Monitor{Url: url, VariantMap: make(map[int64]bool), notify: notify, proxyBroker: pb, pageWorkers: pageWorkers, maxProducts: maxProducts, log: log}
}

// InitializeVariants establishes the store's baseline from one complete crawl.
//
// A crawl with missed pages is refused here although a watch crawl accepts it:
// every variant absent from the baseline reads as newly listed on the next
// cycle, so one missing page would report a page of false arrivals.
//
// @spec ACQ-FAIL-006
func (m *Monitor) InitializeVariants(ctx context.Context) error {
	m.log.Info("initializing variants")
	crawl, err := FetchAllProducts(ctx, m.Url, m.nextClient, m.pageWorkers, m.maxProducts)
	if err != nil {
		return err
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

func missedPageNumbers(missed []MissedPage) []int {
	pages := make([]int, len(missed))
	for i, p := range missed {
		pages[i] = p.Page
	}
	return pages
}

// StartWatching polls the store until ctx is cancelled.
//
// A crawl that missed pages still succeeded: it ends a run of failures rather
// than extending one, and its gaps are reported once, on their own line.
//
// @spec ACQ-FAIL-004, ACQ-FAIL-017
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
		crawl, err := FetchAllProducts(ctx, m.Url, m.nextClient, m.pageWorkers, m.maxProducts)
		if err != nil {
			// Give up only if the context is done — that is a real shutdown.
			if ctx.Err() != nil {
				return ctx.Err()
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

		if failures > 0 {
			m.log.Info("fetch recovered", "after_failures", failures)
			failures = 0
		}

		if len(crawl.Missed) > 0 {
			m.log.Warn("crawl missed pages",
				"missed", len(crawl.Missed),
				"pages", missedPageNumbers(crawl.Missed),
				"attempts", crawl.Missed[0].Attempts,
			)
			for _, p := range crawl.Missed {
				m.log.Debug("missed page", "page", p.Page, "err", p.Err)
			}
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

// nextClient returns a client bound to the next proxy in the rotation, or a
// direct one if no proxy is usable.
//
// It returns a client rather than assigning one to the Monitor because a crawl
// fetches its pages concurrently: sharing a mutable client field across those
// goroutines would be a data race, and they each want a different proxy anyway.
// Safe for concurrent use — ProxyManager.GetProxy holds a mutex.
//
// An empty pool goes direct without a word: running without proxies is
// announced once at startup, and saying it again here would be a line for every
// page of every crawl.
//
// @spec ACQ-PROXY-005
func (m *Monitor) nextClient() *http.Client {
	if m.proxyBroker.Size() == 0 {
		return &http.Client{Timeout: requestTimeout}
	}

	proxy, err := m.proxyBroker.GetProxy()
	if err != nil {
		m.log.Warn("failed to get proxy, using local client", "err", err)
		return &http.Client{Timeout: requestTimeout}
	}

	proxyUrl, err := url.Parse(proxy.Stringify())
	if err != nil {
		m.log.Warn("failed to parse proxy url, using local client", "err", err)
		return &http.Client{Timeout: requestTimeout}
	}

	return &http.Client{
		Timeout:   requestTimeout,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyUrl)},
	}
}

// errPastPageLimit reports that a page lies beyond what the endpoint will
// paginate to. Shopify answers such a request with 400, which is otherwise
// indistinguishable from a malformed one — the difference is that this only
// counts as the end of the catalogue on a page after the first.
var errPastPageLimit = errors.New("beyond the endpoint's pagination limit")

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
}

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
// nextClient is called once per page. It must be safe to call concurrently.
//
// @spec ACQ-PAGE-001, ACQ-PAGE-002, ACQ-PAGE-003, ACQ-PAGE-004, ACQ-PAGE-007, ACQ-DEPTH-001, ACQ-DEPTH-002, ACQ-DEPTH-003, ACQ-DEPTH-004
// @spec ACQ-FAIL-003, ACQ-FAIL-014, ACQ-FAIL-015, ACQ-FAIL-016, ACQ-FAIL-018
func FetchAllProducts(ctx context.Context, shopifyBaseUrl string, nextClient func() *http.Client, concurrency, maxProducts int) (Crawl, error) {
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

	for start := 1; lastPage == 0 || start <= lastPage; start += concurrency {
		width := concurrency
		if lastPage > 0 && start+width-1 > lastPage {
			width = lastPage - start + 1
		}

		pages := make([][]utils.Product, width)
		errs := make([]error, width)
		attempts := make([]int, width)

		var wg sync.WaitGroup
		for i := range width {
			wg.Add(1)
			go func() {
				defer wg.Done()
				page := start + i

				var err error
				for attempts[i] = 1; attempts[i] <= pageAttempts; attempts[i]++ {
					var products []utils.Product
					products, err = FetchProductPage(ctx, shopifyBaseUrl, page, nextClient())
					if err == nil {
						pages[i] = products
						return
					}
					// The pagination ceiling is an answer, not a failure; asking
					// again through another proxy gets the same 400.
					if errors.Is(err, errPastPageLimit) || ctx.Err() != nil {
						errs[i] = fmt.Errorf("page %d: %w", page, err)
						return
					}
				}

				attempts[i] = pageAttempts
				errs[i] = fmt.Errorf("page %d after %d attempts: %w", page, pageAttempts, err)
			}()
		}
		wg.Wait()

		// Requests cut off by shutdown look like failed pages. They are not a
		// gap in the catalogue, and half a catalogue must not reach detection
		// as though it were a crawl.
		if err := ctx.Err(); err != nil {
			return Crawl{}, err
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
		if len(missed) == width {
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
