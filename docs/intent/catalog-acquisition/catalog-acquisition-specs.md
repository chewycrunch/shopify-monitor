# Catalog Acquisition — Specs

Specs owned by `docs/intent/catalog-acquisition/catalog-acquisition-design.md`
(prefix `ACQ`).

A *crawl* is one complete read of one store's catalogue. A *baseline crawl* is
the crawl that establishes a store's initial availability record; every later
crawl is a *watch crawl*. Both are catalogue reads and share the paging and
proxy rules below; they differ only where a spec names one of them.

## Paging

- [x] **ACQ-PAGE-001**: When requesting a page of a store's catalogue, the system shall request the endpoint's maximum page size of 250 products.
- [x] **ACQ-PAGE-002**: When beginning a crawl, the system shall request pages starting at page 1 and increasing by one, without gaps.
- [x] **ACQ-PAGE-003**: When a requested page returns fewer products than the requested page size, the system shall treat that page as the final page of the catalogue and request no further pages for that crawl.
- [x] **ACQ-PAGE-004**: When a crawl completes, the system shall present the products of all fetched pages in ascending page order, regardless of the order in which the pages were received.
- [x] **ACQ-PAGE-005**: When reading a product from a catalogue page, the system shall read its identifier, title, and handle, and for each of its variants the variant's identifier, title, and availability.
- [x] **ACQ-PAGE-006**: When a store's first catalogue page returns no products, the system shall complete the crawl reporting an empty catalogue rather than an error.
- [x] **ACQ-PAGE-008**: If a catalogue page after the first is refused because it lies beyond the endpoint's pagination limit, then the system shall end the crawl with the pages already read rather than failing it.
- [x] **ACQ-PAGE-009**: If the first catalogue page of a crawl is refused as a bad request, then the system shall fail the crawl.
- [x] **ACQ-PAGE-007**: The system shall request the same page size for every page of a crawl.
- [x] **ACQ-DEPTH-001**: When a store is configured with a maximum product count greater than zero, the system shall stop a crawl once it has collected that many products and shall return no more than that many.
- [x] **ACQ-DEPTH-002**: When a store is configured with a maximum product count greater than zero, the system shall request no more pages than are needed to reach that count.
- [x] **ACQ-DEPTH-003**: Where a store is configured with a maximum product count of zero, the system shall crawl until the catalogue ends rather than stopping at a product count.
- [x] **ACQ-DEPTH-004**: When a store's catalogue ends before its configured maximum product count is reached, the system shall complete the crawl with the products the catalogue held.

## Proxy rotation

- [x] **ACQ-PROXY-001**: When issuing a catalogue page request, the system shall draw the next proxy from the shared pool for that individual request, rather than reusing one proxy for a whole crawl.
- [x] **ACQ-PROXY-002**: The system shall draw proxies for every monitored store from one shared pool, rather than assigning a distinct pool or partition to each store.
- [x] **ACQ-PROXY-003**: While the proxy pool holds at least one entry but fewer entries than the configured page concurrency, the system shall issue no more concurrent page requests within one crawl than there are proxies in the pool.
- [x] **ACQ-PROXY-004**: While the proxy pool is empty, the system shall issue the page requests of any one crawl one at a time.
- [x] **ACQ-PROXY-005**: When the process starts with an empty proxy pool, whether because the proxies file is absent or because it holds no entries, the system shall report once, naming the proxies file, that catalogue requests will use direct connections, and shall not report it again for any page request.
- [x] **ACQ-PROXY-009**: When the process starts with a proxy pool holding fewer entries than the configured page concurrency, the system shall report once for the process both the configured page concurrency and the page concurrency it will use.
- [x] **ACQ-PROXY-006**: If a proxy entry cannot be parsed into a usable URL, then the system shall report that entry as unusable and issue the request over a direct connection.
- [x] **ACQ-PROXY-007**: When rendering a proxy as a URL, the system shall include an explicit scheme, and shall percent-encode any credentials it carries.
- [x] **ACQ-PROXY-008**: While page requests for any store are being issued concurrently, the system shall advance the shared pool's rotation without data races.

## Crawl failure and timing

- [x] **ACQ-FAIL-001**: The system shall abandon an individual catalogue page request that has not completed within the configured per-request timeout.
- [x] **ACQ-FAIL-002**: When a crawl has not completed within the configured crawl deadline, measured from the start of that crawl alone and excluding the wait between crawls, the system shall cancel every page request of that crawl still in flight and shall request no further pages for that crawl.
- [x] **ACQ-FAIL-019**: When a watch crawl reaches the crawl deadline after its first page has been read, the system shall complete that crawl with the pages already read, recording as missed each page of the concurrently issued group in progress that had not completed, and shall not record as missed any page after that group.
- [x] **ACQ-FAIL-020**: When a watch crawl completes after the crawl deadline cancelled any of its page requests, the system shall report, once for that crawl, that the deadline was reached and the highest-numbered page it read.
- [x] **ACQ-FAIL-021**: If any crawl reaches the crawl deadline before its first page has been read, then the system shall fail that crawl.
- [x] **ACQ-FAIL-022**: If a baseline crawl reaches the crawl deadline, then the system shall treat that baseline crawl as failed, whether or not any page was recorded as missed.
- [x] **ACQ-FAIL-023**: Where no crawl deadline is configured, the system shall apply a crawl deadline of 120000 milliseconds.
- [x] **ACQ-FAIL-003**: If a page request other than the first page's fails during a watch crawl, then the system shall retain the pages that succeeded, record the failed page as missed, and continue the crawl rather than discarding it — except that a page numbered after the crawl's final page, as established by `ACQ-PAGE-003`, shall be disregarded rather than recorded as missed.
- [x] **ACQ-FAIL-004**: When a watch crawl completes with one or more missed pages, the system shall report, once for that crawl, how many pages were missed, which page numbers they were, and the greatest number of attempts any of them used.
- [x] **ACQ-FAIL-014**: If the first page request of any crawl fails, then the system shall fail that crawl.
- [x] **ACQ-FAIL-015**: If every page request in one concurrently issued group of page requests that does not include the first page fails during a crawl, then the system shall end that crawl with the pages read before that group, counting each page of that group as missed, and shall request no further pages for that crawl.
- [x] **ACQ-FAIL-016**: When a crawl of a store configured with a maximum product count greater than zero misses one or more pages, the system shall not request pages beyond those the maximum product count requires in order to make up the missed products.
- [x] **ACQ-FAIL-017**: When a watch crawl completes with one or more missed pages, or completes because it reached the crawl deadline or because no address was available for its next group of page requests, the system shall treat that crawl as succeeded rather than failed for the purposes of counting and reporting consecutive watch crawl failures.
- [x] **ACQ-FAIL-018**: If the process begins shutting down while a crawl is in progress, then the system shall fail that crawl rather than complete it with missed pages, and shall not examine its products for changes, including where the crawl deadline is reached at the same moment.
- [x] **ACQ-FAIL-006**: If any page request fails during a baseline crawl, then the system shall treat the entire baseline crawl as failed and shall not establish a partial baseline.
- [x] **ACQ-FAIL-007**: When a baseline crawl fails, the system shall retry the baseline crawl in full until it completes or the process is shutting down.
- [x] **ACQ-FAIL-008**: If a watch crawl fails entirely, then the system shall retry on the next cycle rather than ending that store's monitoring.
- [x] **ACQ-FAIL-009**: While consecutive watch crawls for a store are failing, the system shall report each failure with the number of consecutive failures so far.
- [x] **ACQ-FAIL-010**: When a watch crawl succeeds for a store whose previous crawl failed, the system shall report the recovery once, naming how many consecutive failures preceded it.
- [x] **ACQ-FAIL-011**: If a catalogue page request fails, then the system shall retry that page, drawing a different proxy for each attempt, before treating the page as failed.
- [x] **ACQ-FAIL-012**: When a catalogue page has failed every permitted attempt, the system shall report how many attempts were made.
- [x] **ACQ-FAIL-013**: If a catalogue page is refused because it lies beyond the endpoint's pagination limit, then the system shall not retry that page.

## Resting rate-limited addresses

An *address* is a proxy in the pool or, when the pool is empty, the local
address that direct connections leave from. An address is *available* while it
is not resting.

- [x] **ACQ-REST-001**: When a page request is answered with HTTP 429, the system shall mark the address drawn for that request as resting for seven minutes from that response — the pool entry drawn, even where that entry could not be used and the request left over a direct connection.
- [x] **ACQ-REST-002**: While an address is resting, the system shall issue no page request through it for any store.
- [x] **ACQ-REST-003**: When an address's rest ends, the system shall return it to rotation without operator action.
- [x] **ACQ-REST-004**: If a page request is answered with HTTP 429 through an address that is already resting, then the system shall leave the end of that address's rest unchanged.
- [x] **ACQ-REST-005**: The system shall mark an address as resting only in response to HTTP 429, and shall treat every other refused response as an ordinary page failure.
- [x] **ACQ-REST-006**: When issuing a concurrently issued group of page requests, the system shall issue no more requests than there are available addresses at that moment, and shall draw a distinct available address for each request in the group.
- [x] **ACQ-REST-007**: If no address is available when a further attempt at a page would be made, then the system shall treat that page as failed after the attempts already made.
- [x] **ACQ-REST-008**: If no address is available when a crawl that has read its first page would issue its next concurrently issued group of page requests, then the system shall complete that crawl with the pages already read and shall not record the pages it did not issue as missed.
- [x] **ACQ-REST-009**: If no address is available when a crawl would issue its first page, then the system shall skip that crawl without examining any products, shall not count it as a failure for the purposes of counting and reporting consecutive failures, neither incrementing nor resetting that count, shall report it at debug level only, and shall begin that store's next crawl after its configured interval.
- [x] **ACQ-REST-010**: If a baseline crawl that has read its first page completes without issuing every page because no address was available, then the system shall treat that baseline crawl as failed.
- [x] **ACQ-REST-011**: When an address begins resting, the system shall report once, identifying the address by host and port without any credentials it carries, the time at which it will return to rotation.
- [x] **ACQ-REST-012**: When an address whose rest has ended is next considered for a draw, the system shall report once that it has returned to rotation and the time its rest ended.
- [x] **ACQ-REST-013**: When a watch crawl completes because no address was available for its next group of page requests, the system shall report, once for that crawl, that it stopped for want of an available address and the highest-numbered page it read.

## Poll cadence

- [x] **ACQ-CADENCE-001**: When any crawl for a store completes, whether baseline or watch, the system shall wait that store's configured interval before beginning that store's next crawl, so that a store's crawls never overlap.
- [x] **ACQ-CADENCE-002**: When a store begins monitoring, the system shall issue its baseline crawl without first waiting that store's configured interval.
