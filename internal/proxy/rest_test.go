package proxy

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// clock is a settable time source for the pool.
type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

// restingPool loads entries and gives the pool a fake clock and a captured log.
func restingPool(t *testing.T, contents string) (*ProxyManager, *clock, *bytes.Buffer) {
	t.Helper()
	pm, err := loadString(t, contents)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	pm.now = c.now
	var buf bytes.Buffer
	pm.SetLogger(slog.New(slog.NewJSONHandler(&buf, nil)))
	return pm, c, &buf
}

func records(t *testing.T, buf *bytes.Buffer, msg string) []map[string]any {
	t.Helper()
	var out []map[string]any
	dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	for dec.More() {
		var r map[string]any
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		if r["msg"] == msg {
			out = append(out, r)
		}
	}
	return out
}

func names(addrs []Address) []string {
	out := make([]string, len(addrs))
	for i, a := range addrs {
		out[i] = a.String()
	}
	return out
}

// @spec ACQ-REST-001, ACQ-REST-002, ACQ-REST-003
func TestARestedProxyIsSkippedForSevenMinutes(t *testing.T) {
	pm, c, _ := restingPool(t, "a.com:1\nb.com:2\nc.com:3\n")

	first := pm.Draw(1)[0]
	pm.Rest(first)

	if got := pm.Available(); got != 2 {
		t.Fatalf("%d available after resting one of three, want 2", got)
	}
	for range 10 {
		for _, a := range pm.Draw(3) {
			if a.String() == first.String() {
				t.Fatalf("resting %s was drawn", first)
			}
		}
	}

	c.advance(RestPeriod - time.Second)
	if pm.Available() != 2 {
		t.Errorf("%s rejoined before its seven minutes were up", first)
	}

	c.advance(time.Second)
	if pm.Available() != 3 {
		t.Errorf("%s did not rejoin rotation when its rest ended", first)
	}
}

// @spec ACQ-REST-004
func TestALaterRateLimitDoesNotExtendARest(t *testing.T) {
	pm, c, buf := restingPool(t, "a.com:1\n")

	a := pm.Draw(1)[0]
	pm.Rest(a)
	c.advance(3 * time.Minute)
	pm.Rest(a)

	c.advance(RestPeriod - 3*time.Minute)
	if pm.Available() != 1 {
		t.Error("a second 429 during the rest extended it")
	}
	if n := len(records(t, buf, "proxy rate limited, resting")); n != 1 {
		t.Errorf("resting was reported %d times, want once", n)
	}
}

// A batch takes distinct addresses, never more than are available, never one
// that is resting.
//
// @spec ACQ-REST-006
func TestDrawHandsOutDistinctAvailableAddresses(t *testing.T) {
	pm, _, _ := restingPool(t, "a.com:1\nb.com:2\nc.com:3\n")
	pm.Rest(pm.Draw(1)[0])

	got := pm.Draw(5)
	if len(got) != 2 {
		t.Fatalf("drew %d addresses (%v) with two available, want 2", len(got), names(got))
	}
	if got[0].String() == got[1].String() {
		t.Errorf("drew %v; the addresses in one draw must differ", names(got))
	}
}

// Without proxies the local address is the one address, and it rests too.
//
// @spec ACQ-REST-001, ACQ-REST-002
func TestTheLocalAddressRests(t *testing.T) {
	pm, c, _ := restingPool(t, "")

	got := pm.Draw(3)
	if len(got) != 1 {
		t.Fatalf("an empty pool drew %d addresses, want the one local address", len(got))
	}
	if _, ok := got[0].Proxy(); ok {
		t.Error("the local address claims to be a proxy")
	}

	pm.Rest(got[0])
	if n := len(pm.Draw(1)); n != 0 {
		t.Errorf("drew %d addresses while the local address rests, want none", n)
	}

	c.advance(RestPeriod)
	if n := len(pm.Draw(1)); n != 1 {
		t.Error("the local address did not return after its rest")
	}
}

// @spec ACQ-REST-011
func TestRestingIsReportedWithoutCredentials(t *testing.T) {
	pm, c, buf := restingPool(t, "a.com:8080:user:s3cret\n")

	start := c.t
	pm.Rest(pm.Draw(1)[0])

	got := records(t, buf, "proxy rate limited, resting")
	if len(got) != 1 {
		t.Fatalf("got %d resting reports, want 1", len(got))
	}
	if got[0]["level"] != "WARN" {
		t.Errorf("resting reported at %v, want WARN", got[0]["level"])
	}
	if got[0]["proxy"] != "a.com:8080" {
		t.Errorf("resting report names %v, want a.com:8080", got[0]["proxy"])
	}
	if want := start.Add(RestPeriod).Format(time.RFC3339Nano); got[0]["until"] != want {
		t.Errorf("resting report gives until %v, want %v", got[0]["until"], want)
	}
	if strings.Contains(buf.String(), "s3cret") || strings.Contains(buf.String(), "user") {
		t.Error("a resting report carries the proxy's credentials")
	}
}

// The pool has no timer: it notices a rest has ended the next time it is asked
// for addresses, and says so then, once.
//
// @spec ACQ-REST-012
func TestReturnToRotationIsReportedOnceAtTheNextDraw(t *testing.T) {
	pm, c, buf := restingPool(t, "a.com:1\nb.com:2\n")

	start := c.t
	pm.Rest(pm.Draw(1)[0])
	c.advance(RestPeriod + time.Minute)

	if n := len(records(t, buf, "proxy back in rotation")); n != 0 {
		t.Fatalf("return reported %d times before anything drew; want none yet", n)
	}
	pm.Draw(2)
	pm.Draw(2)

	got := records(t, buf, "proxy back in rotation")
	if len(got) != 1 {
		t.Fatalf("return reported %d times, want once", len(got))
	}
	if got[0]["proxy"] != "a.com:1" {
		t.Errorf("return report names %v, want a.com:1", got[0]["proxy"])
	}
	if want := start.Add(RestPeriod).Format(time.RFC3339Nano); got[0]["rested_until"] != want {
		t.Errorf("return report gives rested_until %v, want %v", got[0]["rested_until"], want)
	}
}
