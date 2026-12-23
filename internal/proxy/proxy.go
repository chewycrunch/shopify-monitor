package proxy

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// RestPeriod is how long an address stays out of rotation after a 429: the
// measured recovery time with no requests, rounded up. Using an address during
// its cooldown extends the cooldown, so it is not used at all.
const RestPeriod = 7 * time.Minute

// localIndex keys the local address — the one direct connections leave from —
// in the rest table. It is the pool's only address when no proxies are loaded.
const localIndex = -1

type Proxy struct {
	Host string
	Port string
	User string
	Pass string
}

// ProxyManager hands out addresses round-robin to every store's goroutines, and
// keeps the ones resting after a 429 out of rotation. One mutex guards the
// rotation and the rest table together.
type ProxyManager struct {
	mu      sync.Mutex
	proxies []Proxy
	start   int
	size    int

	// restUntil maps a resting address's index to the end of its rest.
	restUntil map[int]time.Time
	now       func() time.Time
	log       *slog.Logger
}

func NewProxyManager(initialCapacity int) *ProxyManager {
	return &ProxyManager{
		proxies:   make([]Proxy, 0, initialCapacity),
		restUntil: map[int]time.Time{},
		now:       time.Now,
	}
}

// SetLogger directs the pool's reports of resting and returning addresses.
// Without one they go to slog's default logger.
func (pm *ProxyManager) SetLogger(l *slog.Logger) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.log = l
}

func (pm *ProxyManager) logger() *slog.Logger {
	if pm.log != nil {
		return pm.log
	}
	return slog.Default()
}

// An Address is somewhere a request can leave from: a proxy in the pool, or
// the local address when the pool is empty.
type Address struct {
	index int
	proxy Proxy
}

// Proxy returns the proxy this address sends through, and false for the local
// address.
func (a Address) Proxy() (Proxy, bool) {
	return a.proxy, a.index != localIndex
}

// String names the address by host and port, never its credentials, so it is
// safe to log.
func (a Address) String() string {
	if a.index == localIndex {
		return "direct"
	}
	return net.JoinHostPort(a.proxy.Host, a.proxy.Port)
}

func (pm *ProxyManager) LoadProxiesFromFile(file *os.File) error {
	scanner := bufio.NewScanner(file)
	for line := 1; scanner.Scan(); line++ {
		proxyStr := strings.TrimSpace(scanner.Text())

		// Blank lines and comments are how people annotate these files; a
		// trailing newline alone produces one. Neither is a proxy.
		if proxyStr == "" || strings.HasPrefix(proxyStr, "#") {
			continue
		}

		proxy, err := newProxy(proxyStr)
		if err != nil {
			return fmt.Errorf("line %d: %w", line, err)
		}
		pm.addProxy(proxy)
	}

	if err := scanner.Err(); err != nil {
		return err
	}

	return nil
}

func (pm *ProxyManager) addProxy(proxy Proxy) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	pm.proxies = append(pm.proxies, proxy)
	pm.size++
}

// Size reports how many proxies the pool holds.
func (pm *ProxyManager) Size() int {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	return pm.size
}

// Draw hands out up to n distinct addresses that are not resting, continuing
// the rotation. It returns fewer, or none, when fewer are available: a batch is
// narrowed to what it can spread across, never doubled up on what remains.
//
// The draw is indivisible, so a batch's addresses are distinct even while
// other stores draw at the same moment. With no proxies loaded, the single
// address is the local one.
//
// The pool keeps no timer. A rest that has ended is noticed here, at the next
// draw, and reported then.
//
// @spec ACQ-PROXY-001, ACQ-PROXY-008, ACQ-REST-002, ACQ-REST-003, ACQ-REST-006, ACQ-REST-012
func (pm *ProxyManager) Draw(n int) []Address {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	now := pm.now()
	for idx, until := range pm.restUntil {
		if !now.Before(until) {
			delete(pm.restUntil, idx)
			pm.logger().Info("proxy back in rotation",
				"proxy", pm.addressAt(idx).String(),
				"rested_until", until,
			)
		}
	}

	if n < 1 {
		return nil
	}
	if pm.size == 0 {
		if _, resting := pm.restUntil[localIndex]; resting {
			return nil
		}
		return []Address{{index: localIndex}}
	}

	var out []Address
	for scanned := 0; scanned < pm.size && len(out) < n; scanned++ {
		idx := pm.start
		pm.start = (pm.start + 1) % pm.size
		if _, resting := pm.restUntil[idx]; resting {
			continue
		}
		out = append(out, pm.addressAt(idx))
	}
	return out
}

// Rest takes an address out of rotation for every store for RestPeriod. A rest
// already under way is left as it is: a 429 from a request sent before it began
// says nothing new.
//
// @spec ACQ-REST-001, ACQ-REST-004, ACQ-REST-011
func (pm *ProxyManager) Rest(a Address) {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	now := pm.now()
	if until, resting := pm.restUntil[a.index]; resting && now.Before(until) {
		return
	}
	until := now.Add(RestPeriod)
	pm.restUntil[a.index] = until
	pm.logger().Warn("proxy rate limited, resting",
		"proxy", a.String(),
		"until", until,
	)
}

// Available reports how many addresses could be drawn now.
func (pm *ProxyManager) Available() int {
	pm.mu.Lock()
	defer pm.mu.Unlock()

	now := pm.now()
	resting := func(idx int) bool {
		until, ok := pm.restUntil[idx]
		return ok && now.Before(until)
	}
	if pm.size == 0 {
		if resting(localIndex) {
			return 0
		}
		return 1
	}
	n := 0
	for idx := range pm.size {
		if !resting(idx) {
			n++
		}
	}
	return n
}

func (pm *ProxyManager) addressAt(idx int) Address {
	if idx == localIndex {
		return Address{index: localIndex}
	}
	return Address{index: idx, proxy: pm.proxies[idx]}
}

func newProxy(proxyStr string) (Proxy, error) {
	spl := strings.Split(proxyStr, ":")

	if len(spl) != 2 && len(spl) != 4 {
		return Proxy{}, fmt.Errorf("malformed proxy %q: want host:port or host:port:user:pass", proxyStr)
	}

	p := Proxy{
		Host: spl[0],
		Port: spl[1],
	}

	if len(spl) == 4 {
		p.User = spl[2]
		p.Pass = spl[3]
	}

	return p, nil
}

// Stringify renders the proxy as a URL for http.Transport.
//
// The scheme is not optional. url.Parse reads a bare "host:port" as scheme
// "host" with an empty Host and returns no error, so a schemeless proxy is not
// rejected anywhere — it silently becomes a transport that dials :0 and fails
// every request with "can't assign requested address".
//
// Built through net/url rather than fmt so credentials containing @ or : are
// escaped instead of corrupting the URL, and so IPv6 hosts get their brackets.
func (p *Proxy) Stringify() string {
	if p.Host == "" || p.Port == "" {
		return ""
	}

	u := url.URL{
		Scheme: "http",
		Host:   net.JoinHostPort(p.Host, p.Port),
	}

	if p.User != "" || p.Pass != "" {
		u.User = url.UserPassword(p.User, p.Pass)
	}

	return u.String()
}
