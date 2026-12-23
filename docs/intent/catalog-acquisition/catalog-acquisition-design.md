---
parent: high-level-design
prefix: ACQ
---

# Catalog Acquisition

## Context and Design Philosophy

This segment owns one question: how to read a store's complete catalogue,
repeatedly, without being cut off.

Paging and proxy rotation are one concern rather than two. The rate limit that
governs this system is imposed on the client address across all of Shopify, so
the number of pages a crawl fetches and the number of addresses available to
fetch them are the same budget viewed from two ends. Splitting them across
segments would leave the budget owned by neither.

The guiding constraint is that **the endpoint gives no negative
acknowledgement**. It never says "there are more products than you asked for"
or "you are reading a stale slice." A caller that asks the wrong question gets a
plausible-looking answer. Every rule below exists because some default produces
a confidently wrong result.

## The Catalogue Endpoint

`GET {store}/products.json`, unauthenticated, returning a JSON object with a
`products` array.

| Parameter | Behaviour |
| --- | --- |
| `limit` | Products per page. **Defaults to 30 when omitted; maximum 250.** |
| `page` | 1-based page number. |
| `order` | **Accepted and ignored.** |

Only the fields the diff needs are read: product `id`, `title`, `handle`, and
each variant's `id`, `title`, and `available`. The response carries
substantially more — description HTML, image metadata, pricing — which dominates
the payload but is not consumed.

### Ordering is by publication date, descending, and is not negotiable

Products are returned newest-published first. The ordering is stable and
continuous across page boundaries: the last item of a page is always older than
the first item of the next.

`order` is accepted and silently ignored — requesting `published_at asc`,
`updated_at desc`, or `id asc` all return the same descending publication order.
There is no way to ask the endpoint for the most recently *changed* products.

This is the single most consequential fact in this segment. **A stock change
does not alter publication date.** A product that restocks does not move toward
the first page. Reading only the first page therefore bounds the monitor to
recently published products and cannot observe a restock anywhere else in the
catalogue — while still producing a healthy-looking variant count that conceals
the gap.

### Termination

The endpoint reports no total count, so the end of the catalogue is discovered
rather than known. Two behaviours bound the walk:

- A page past the end returns HTTP 200 with an empty `products` array.
- An absurd page number returns HTTP 400.

A page shorter than the requested `limit` is therefore the last page, and a
crawl that keeps asking terminates on its own rather than looping forever.

**A short page is trusted as the end of the catalogue.** The endpoint offers no
way to distinguish a genuinely final page from a truncated one, and no
independent product count exists to check against, so no cross-check is
attempted.

### The endpoint stops at 25,000 products

Pagination is bounded by *offset*, not page count: `limit=250&page=101` is
refused with HTTP 400, while `limit=50&page=101` succeeds. Both reach the same
wall at 25,000 products, so the maximum page size is also the cheapest way to
reach it — a smaller page size only spends more requests arriving at the same
place.

A request past that offset is refused with 400, which is the same answer a
malformed request gets. On a page after the first it is the end of what can be
read and ends the crawl with what it already has; on the first page it is a bad
request and fails. A catalogue larger than the offset limit has no short page to
stop on, so without this distinction the largest stores can never complete a
crawl at all.

Nothing beyond that offset is reachable through this endpoint. The store's
sitemaps do list the whole catalogue, but they carry no availability, and their
`lastmod` moves in bulk rather than per change, so they cannot stand in for it.
`since_id` is accepted and ignored; cursor pagination belongs to the
authenticated Admin API, not this one.

### Scale, and why depth is capped

Catalogues are far larger than the first page suggests, and their value is
concentrated at the front. Sampled across one monitored store:

| Page | Oldest product on it | Variants in stock |
| --- | --- | --- |
| 1 | 2 days old | 75% |
| 10 | 2 months | 29% |
| 25 | 3 months | 27% |
| 50 | 5 months | 0.5% |
| 100 | ~4 years | 0.4% |

That store holds roughly 35,800 products and 350,000 variants; 25,000 products
are reachable, of which the first quarter hold nearly all the live inventory.
Past roughly page 30 the catalogue is an archive — years old, effectively sold
out, and unlikely to change.

Reading to the reachable limit therefore spends most of its bandwidth watching
products that will not restock. Crawl depth is capped instead, in products
rather than pages, and set per store: a store whose whole catalogue fits in one
page needs no cap worth the name, while a large one is read only as deep as its
inventory is live.

Capping depth also shrinks the failure surface. A crawl's chance of hitting a
transient error grows with its request count, and a baseline crawl must be
complete — so a hundred-request crawl is markedly harder to complete cleanly
than a twenty-four-request one.

## Rate Limiting

Shopify rate limits the **client address**, not the store, and the limit spans
every Shopify-hosted storefront at once.

Measured against live stores:

| Observation | Measurement |
| --- | --- |
| Requests to trip `429` from a cold address | ~24 in rapid succession |
| Effect on other, untouched Shopify stores | Immediately `429` from the same address |
| Recovery with no successful requests | ~420 s |
| Second trip after recovery | On the first request |

Two consequences follow, and both are load-bearing.

**Proxies cannot be partitioned per store.** A proxy spent reading one store is
spent for every other store simultaneously. The pool is a single shared
resource, and the meaningful budget is total requests per second across all
stores divided by pool size — not per-store request rate.

**A rate-limited address must be rested, not retried.** The penalty compounds:
continuing to issue requests during a cooldown extends it, and the second trip
came far sooner than the first. Backoff has to be measured in minutes.

## Crawl Mechanics

A crawl walks pages in concurrent batches, each request drawing its own proxy,
stopping at the first short page.

```mermaid
flowchart LR
    S[start batch at page N] --> F["fetch N … N+k-1<br/>concurrently, one proxy each"]
    F --> A[append succeeded pages<br/>in page order]
    A --> C{short page<br/>succeeded?}
    C -->|yes| DONE[return catalogue<br/>+ pages missed]
    C -->|no| S
```

**Why concurrent rather than sequential.** Three reasons, in order of weight:

1. *Address spread.* A sequential crawl through one client would issue a dozen
   requests in seconds from one address — the shape that trips `429`. Drawing a
   fresh proxy per page reduces it to one request per address.
2. *Snapshot coherence.* Because ordering is by publication date, a product
   published mid-crawl shifts every later product down one position. A product
   sitting near a boundary the crawl has already passed is displaced onto a page
   already read, and is missed for that cycle. Compressing a crawl from seconds
   to about a second narrows that window rather than closing it.
3. Wall-clock time.

**Why batches rather than full parallelism.** Where the crawl is uncapped the
page count is unknown before the walk begins, so the batch is a speculative
read-ahead, and overshooting the end costs a few empty responses of a few
hundred bytes each.

A capped crawl does not need to speculate. The cap is a product count and the
page size is fixed, so the pages required are known before the first request and
the walk asks for exactly those. A store capped below one page's worth issues a
single request rather than a batch of them.

**Page size is fixed for every request in a crawl.** A page number addresses an
offset of page size times page index, so varying the size mid-walk would skip or
repeat products. The cap is applied to the accumulated results afterwards, which
is also why it is expressed in products: it means the same thing regardless of
what the page size happens to be.

**Ordering is preserved.** Pages are appended in page order regardless of
completion order, so a crawl's output is identical to a sequential read's.

### Batch width is bounded by the pool

Rotation wraps around the pool, so a batch wider than the pool sends several of
its requests through the same address simultaneously — precisely the pattern
rotation exists to avoid. Effective batch width is therefore the smaller of the
configured width and the pool size.

With no proxies at all, every request already leaves from one address, so batch
width collapses to one: concurrency cannot spread what has nowhere to spread,
and a burst from a single address is the fastest way to a `429`.

The pool's membership is read once at startup and never changes while the
process runs, so the effective width is settled once per store when its monitor
is built rather than recomputed for every batch. Reloading proxies at runtime
would invalidate this, and would have to recompute it.

Which members are *available* does change: a proxy resting after a `429` (see
Proxy Rotation) is in the pool but must not be used. The settled width is
therefore a ceiling, and each batch is further narrowed to the number of
addresses available when it is issued. A batch never draws more addresses than
are available, so resting entries are what shrink a crawl, not doubled-up
requests on the ones that remain. The walk advances by the pages a batch actually
issued, not by its ceiling: a narrowed batch followed by one that starts a full
ceiling later would skip pages without recording them as missed.

When the pool narrows the configured width, that is reported once at startup,
naming both values: an operator who set a width and sees crawls slower than
expected should not have to infer that the pool overrode it.

This bounds a single crawl, not the process. Several stores crawling at once
each spend up to their width against the same pool, so their requests can still
coincide on one address — see Deferred.

### A crawl is bounded in time

Concurrency already bounds most of this: a batch takes as long as its slowest
page rather than the sum of its pages, so a crawl's worst case is the number of
batches times the per-request timeout times the attempts a page is allowed.

The per-request timeout is therefore the primary bound, and it is set tight: a
proxy that cannot deliver roughly a megabyte of JSON within it is not slow, it
is failing, and the crawl is better off recording the page as missed and moving
on.

A deadline over the whole crawl remains as a backstop, because batch count grows
with catalogue size and retries multiply it: a crawl of a few dozen pages whose
proxies have all gone slow can spend many minutes before every page has used its
attempts. Because a poll cycle is a crawl followed by a wait, the deadline also
bounds how long a store can go unpolled.

The deadline is one global setting, two minutes by default — far above a healthy
crawl, which takes seconds, and well below the worst case of a slow one. It is a
backstop rather than a tuning control, so one value serves every store; a store
whose catalogue genuinely needs longer is the case that would justify a
per-store override, and none does yet.

**A watch crawl that reaches the deadline ends with what it has read** rather
than failing. Every request still in flight is cancelled. Pages already read are
as valid as on any other crawl, and discarding them would waste requests already
charged against the rate-limit budget — the same reasoning that lets a failed
page be skipped. Pages of the cut-off batch that did not complete are counted as
missed, since the crawl knows exactly which they were. The pages after that
batch were never reached; their number is unknown, because an uncapped crawl
does not know where the catalogue ends, so they are not counted as missed.
Instead the crawl reports that it reached the deadline and the last page it
read. The unread remainder is examined on a later cycle. Like any crawl that
completes with gaps, it counts as a success rather than a failure. A crawl that
reaches the deadline before its first page has been read has nothing to stand on
and fails, as any crawl without its first page does.

A baseline crawl that reaches the deadline has missed pages by definition and is
retried in full, like any incomplete baseline.

The deadline is distinct from shutdown, though both cancel the same requests:
shutdown fails the crawl because the process is stopping and nothing will act on
the result; the deadline ends it because the store is slow, and the monitor will
act on what it read.

### A failed page is retried before it counts as failed

A page that fails is tried again a small number of times, each attempt drawing a
different proxy. A retry through the same address would only re-ask the address
that just failed; a retry through another one is a genuinely different question.

This is bounded and deliberately small. The alternative to retrying a page is
re-running the crawl, which on a large catalogue means re-issuing a hundred
requests to recover one — and re-rolling a hundred fresh chances to fail. Since
a baseline crawl must be complete, a crawl of many pages is otherwise unlikely
to ever finish cleanly.

A page refused for lying beyond the pagination limit is not retried: that is a
definite answer about the catalogue, and every proxy will be told the same
thing.

### A failed page is skipped, not fatal

A page that fails does not fail the crawl. The pages that succeeded are kept,
the failures are counted and reported, and the missing region is simply not
examined this cycle — it will be read on the next one.

This is safe because the availability baseline is only ever added to and
updated, never pruned: a product absent from a crawl is not observed to have
been deleted, it is just not looked at (see `change-detection`). Failing the
whole crawl would instead discard pages already paid for out of the rate-limit
budget, which under intermittent proxy failure can prevent any crawl from ever
completing.

Skipping has limits, set by what the crawl can still know:

- **The first page is not skippable.** A crawl with no first page cannot tell
  an unreachable store from an empty catalogue, and has nothing to anchor the
  rest of the walk to, so a failed first page fails the crawl.
- **A batch in which every page fails ends the crawl.** An uncapped walk
  terminates only on a short page or the pagination ceiling; a store that has
  stopped answering produces neither, and the walk would continue until the
  crawl deadline. Ending at the first wholly failed batch bounds the cost of an
  outage to one batch of wasted requests. The crawl keeps the pages read before
  that batch and counts the batch's pages as missed.
- **A missed page may have been the last.** If the final page fails, the walk
  continues and ends on the empty page past it; only the failed page itself is
  lost. Conversely, a page in the same batch numbered after a short page lies
  beyond the catalogue, so its failure is disregarded rather than counted.
- **Shutdown is not a gap.** Requests cancelled because the process is stopping
  fail the crawl outright; a crawl cut short that way is not examined.
- **A cap is a depth, not a quota.** A capped crawl that misses a page does not
  read further to make up the shortfall; the cap bounds how deep the catalogue
  is examined, not how many products are collected.

A crawl that misses pages is still a successful crawl. It reports how many
pages it missed and which ones, once per crawl, so a region that repeatedly
fails is visible; it does not count toward the store's consecutive failures,
and it ends a run of them.

The crawl itself does not know whether it is a baseline. It returns the
products it read together with the pages it missed, and the caller decides
whether a gap is acceptable.

**The baseline crawl is the exception.** The crawl that establishes a store's
initial baseline must be complete. Every variant absent from the baseline is
indistinguishable, on the next cycle, from a newly published one — so a single
missing page at startup yields thousands of spurious new-variant reports. A
baseline crawl that misses any page is retried in full rather than accepted.

## Proxy Rotation

The pool is a rotating list shared by every store, handed out one entry per
request.

Rotation returns a *client* rather than reassigning a shared field. A crawl
fetches its pages concurrently, so a mutable client on the monitor would be
written by several goroutines at once, and those goroutines each want a
different proxy in any case.

The rotation counter is mutated by every store's goroutine concurrently and is
mutex-guarded.

Proxies are optional. An empty or absent pool yields direct connections rather
than an error — correct for a first run, and viable for small catalogues, though
it forfeits the address spread a full crawl depends on. A proxies file that is
missing and one that exists but holds no entries — a freshly seeded template of
comments, say — are the same condition and are treated alike. Running without
proxies is reported once at startup, naming the file, rather than per request,
so the condition is visible without a warning for every page of every crawl. A
proxy that is present but unusable is a different fault and is reported each
time it occurs.

Entries are `host:port` or `host:port:user:pass`. Proxy URLs are always built
with an explicit scheme: a bare `host:port` parses without error into a URL
whose host is empty, producing a transport that silently dials nothing.

### A rate-limited address is rested

A `429` is a statement about the address the request left from, not about the
store that sent it: the limit spans every Shopify storefront, and continuing to
use the address during its cooldown extends the cooldown (see Rate Limiting).
So a `429` takes that address out of rotation for every store at once.

When a request through a proxy is answered with `429`, the pool marks that proxy
as resting for seven minutes — the measured recovery time with no requests,
rounded up — and rotation skips it until the rest ends, after which it rejoins
the rotation on its own. The page is otherwise treated as any failed attempt:
the retry draws a different proxy, so the page usually still succeeds this
cycle.

Running without proxies is the same rule applied to one address. The local
address is the only entry, and a `429` rests it, so every store stops issuing
requests until it recovers. That is correct rather than drastic: the local
address is exactly what Shopify is penalising, and every store would be spending
it.

The rest is fixed rather than escalating. A second trip soon after recovery was
observed, which argues for lengthening the rest on a repeat, but a fixed rest
already removes the behaviour that caused it — continuing to send through a
penalised address — and an escalation schedule would be tuned on a single
observation. It is recorded as deferred.

**When no address is available, the crawl does not wait.** A page that cannot
draw an available address is not requested; the crawl stops issuing pages and
ends with what it has, as it would at the crawl deadline. A crawl that cannot
issue its first page fails, and a baseline that stops short is retried in full,
by the same rules. Waiting would hold the store's poll loop for up to the full
rest — longer than the crawl deadline allows — to spend an address the moment it
recovers, which is when it is most fragile. The store tries again on its next
cycle instead.

**A crawl that cannot begin is skipped, not failed.** If no address is
available when a crawl would issue its first page, nothing has gone wrong with
the store; the process is resting. Counting it as a failure would, while the
local address rests, report a failure for every store on every cycle for seven
minutes. The skipped cycle is noted at debug level and does not touch the
consecutive-failure count. A crawl whose first page was issued and failed — even
for want of an address on a retry — is still a failure.

A rest begins at the first `429` through an address and is not extended by
others. Requests already in flight through that address when it began resting
may also come back `429`; they were sent before the rest and say nothing new.

Addresses for a batch are handed out together, in one indivisible draw of up to
the batch's width, and that draw never includes a resting entry. Two stores
drawing at once can still be handed the same addresses — concurrency across
stores is not bounded (see Deferred) — but no store is ever handed an address
that is resting.

Only `429` rests an address. Other refusals are ordinary failures: whether they
mean anything about the address is not established. The rest is always seven
minutes; whether Shopify's `429` on this endpoint carries a `Retry-After` worth
honouring has not been checked, and it is recorded as deferred. Rest state lives
in memory and is forgotten on restart, like the rest of the process's state.

Resting is reported once per rest, naming the proxy by host and port — never its
credentials — and when it rejoins rotation; rejoining is reported once too. A
crawl that stopped after its first page for want of an available address
reports that once, alongside the last page it read.

## Poll Cadence

A store's cycle is a crawl followed by a wait, in sequence. The interval between
crawls is therefore the crawl's duration plus the configured wait, not the wait
alone — a store set to five seconds whose crawl takes seven polls every twelve.

This is deliberate. Cycles never overlap, so a store whose proxies have gone
slow cannot accumulate concurrent crawls and multiply its own load against a
rate limit it is already struggling with. The configured value is the *rest*
between crawls rather than a target period.

## Failure Handling

Every request carries a timeout; a hung proxy would otherwise hold a crawl
goroutine, and the store's poll loop behind it, indefinitely.

A crawl that fails entirely is retried on the next cycle rather than ending the
store's watch, per the HLD's *keep watching over reporting cleanly* tenet.
Consecutive failures are counted and reported, and recovery is reported once.

## Decisions & Alternatives

| Decision | Chosen | Alternatives Considered | Rationale |
| --- | --- | --- | --- |
| Page size | `limit=250` | Endpoint default (30) | 30 is the default when omitted and caps the monitor at the newest 30 products; 250 is the maximum the endpoint accepts. |
| Catalogue coverage | Full walk every cycle | First page only; first page frequently plus full walk rarely | Publication ordering means a restock never surfaces near the top, so a partial read cannot observe most restocks. Tiered polling would make restock latency depend on catalogue position — the property this project exists to remove. |
| Termination | Stop on first short page, trusted | Fixed page cap; product-count cross-check | The endpoint reports no total. It serves an empty page past the end and 400s on an absurd one, so the walk is self-terminating and a cap would only add a failure mode. No independent count exists to cross-check a short page against. |
| Page fetching | Concurrent batches | Sequential | Sequential concentrates a dozen rapid requests on one address, and stretches the crawl long enough for publication-order drift to hide products. |
| When batch width is settled | Once per store, when its monitor is built, as a ceiling; each batch further narrowed to the addresses available | Recomputed for every batch from the pool size | Pool membership does not change after startup, so the ceiling never needs recomputing. Availability does, as entries rest after a `429`, and only the per-batch narrowing has to see it. |
| Response to a `429` | Rest the address for every store, seven minutes | Back off the store that received it; retry immediately through another proxy and nothing more | The limit attaches to the address across all of Shopify, so backing off one store protects nothing while the others keep spending the penalised address. Using it again during its cooldown extends the cooldown. |
| Rest length | Fixed at seven minutes | Escalating on repeated trips; configurable | Seven minutes is the measured recovery, rounded up. Escalation would be tuned on one observation. A setting would invite shortening it below the recovery it exists to wait out. |
| No address available | End the crawl with what it has | Wait for the first address to recover | Waiting holds the store's poll loop for up to the whole rest, exceeding the crawl deadline, and spends the address the moment it recovers. |
| A crawl with no address for its first page | Skipped: not a failure, noted at debug | Counted as a failed crawl | While the local address rests, counting it would log a failure for every store on every cycle for the whole rest, burying the single line that explains it. |
| Running without proxies | The local address rests like any proxy | Ignore `429` when direct; a separate process-wide pause | It is one rule with one address. The local address is what Shopify is penalising, and every store would otherwise keep spending it. |
| Batch width | Smaller of configured width and pool size; one when no proxies | Configured width as given | Rotation wraps, so a batch wider than the pool puts several simultaneous requests on one address — the pattern rotation exists to prevent. |
| Crawl duration | Tight per-request timeout, with a whole-crawl deadline as backstop | A single generous crawl deadline; per-request timeouts alone | Concurrency means a crawl's worst case is batch count times the per-request timeout, so the per-request value does most of the bounding. The crawl deadline covers catalogues large enough for batch count itself to grow. |
| Watch crawl reaching the deadline | End with the pages read; count the cut-off batch's unfinished pages as missed; report the deadline and last page read | Fail the crawl | The pages read are valid, and failing would discard requests already charged against the rate-limit budget. Pages beyond the cut-off batch are not counted as missed because their number is unknown on an uncapped crawl. |
| Crawl deadline scope | One global setting, 2 minutes by default | A global default with a per-store override in the stores file | The deadline is a backstop, not a tuning control, so one value serves every store. A per-store override adds a stores-file field and its validation for a need no store has yet shown. |
| Failed page | Skip it, keep the rest, report the gap | Fail the whole crawl; retry the page in place | The baseline is never pruned, so an unread region is unexamined rather than misread as deleted. Failing the crawl discards pages already charged against the rate-limit budget. Retrying in place spends more budget at the moment the store is least willing to serve it. |
| End of a failing walk | First batch in which every page fails ends the crawl, keeping earlier pages | Continue until the crawl deadline; cap consecutive missed pages at a fixed count | An unreachable store produces neither a short page nor a ceiling, so an uncapped walk has no other natural stop. A whole failed batch is the clearest signal available, and costs at most one batch of requests. The deadline remains as a backstop rather than the primary stop, since it would spend the entire budget on a store that has already stopped answering. |
| Where completeness is judged | The crawl reports missed pages; the caller decides | A baseline flag passed into the crawl | Paging rules are identical for both kinds of crawl; only the acceptance rule differs, and it belongs to the caller that knows which kind it asked for. |
| Baseline crawl | Must be complete; retried in full | Same partial tolerance as later crawls | A variant missing from the baseline is reported as new on the next cycle, so one missing page at startup yields thousands of spurious reports. |
| Poll cadence | Crawl duration plus configured wait | Fixed period independent of crawl time | Non-overlapping cycles keep a store with slow proxies from multiplying its own load against a limit it is already hitting. |
| Proxy scope | One pool shared by all stores | A partition per store | Rate limiting attaches to the client address across all of Shopify, so a per-store partition isolates nothing while shrinking the effective pool. |
| Rotation granularity | Per request | Per poll cycle | Per cycle sends a whole crawl through a single address, which is the pattern that trips the limit. |
| Rotation interface | Return a client | Reassign a shared client field | Concurrent page fetches would race on a shared field, and each page wants a different proxy regardless. |
| Missing proxy file | Direct connections, reported once at startup | Fatal error; per-request reporting | A first run without proxies should work, and small catalogues do not need address spread. Reporting per request would emit a line for every page of every crawl, burying the condition it is meant to surface. |

## Open Questions & Future Decisions

### Deferred

1. **The rest after a `429` does not escalate.** A second trip soon after a
   recovery was observed once; lengthening the rest on a repeat would answer it,
   but one observation is too little to tune a schedule on, and a fixed rest
   already stops the continued use that compounds the penalty. Whether the
   `429` carries a `Retry-After` header worth honouring instead has not been
   checked against live responses.
2. **Bandwidth is unbounded by design.** A full walk per cycle scales with
   catalogue size times poll frequency. Whether the payload can be narrowed at
   the source — the response is dominated by fields never read — is unverified.
3. **Publication-order drift is narrowed, not eliminated.** A product published
   during a crawl can still be missed for one cycle. It is caught on the next,
   so this costs latency rather than correctness, and no compensation is
   attempted.
4. **`updated_at` semantics are unknown.** Whether it moves on an inventory
   change was not determined; every sampled product carried an identical value
   from a bulk republish. It would not help ordering, since `order` is ignored,
   but it could cheapen diffing.
5. **Concurrency is bounded per crawl, not across stores.** Every store issues
   its baseline crawl the moment monitoring begins, and stores then poll on
   independent intervals, so their crawls overlap freely. Batch width keeps one
   crawl from doubling up on an address, but two stores crawling at once can
   still put simultaneous requests through the same proxy — or, with no proxies,
   several crawls through the one local address. Bounding this needs a request
   budget shared by every store rather than a width per crawl. Harmless at the
   current store count and pool size; it scales the wrong way.
6. **Duplicate proxy entries count twice.** Batch width counts entries as the
   proxies file lists them, so one proxy listed twice lets a batch send two
   simultaneous requests through it. The file is not checked for duplicates.
7. **Empty-page overshoot is unmeasured against the rate limit.** Speculative
   read-ahead issues requests past the end of the catalogue. They are cheap in
   bytes; whether they count toward the request budget is untested.

## References

- `docs/high-level-design.md` — the shared-pool decision and its measurements.
- `docs/intent/store-config/store-config-design.md` — per-store poll interval.
- `docs/intent/change-detection/change-detection-design.md` — the append-only
  baseline this segment's partial-crawl tolerance depends on.
