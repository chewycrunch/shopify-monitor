package config

import (
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// @spec CFG-VALID-013
func TestValidateRefusesANonPositiveCrawlTimeout(t *testing.T) {
	for _, v := range []int{0, -1, -120000} {
		cfg := Config{CrawlTimeout: v}
		err := cfg.validate()
		if err == nil {
			t.Errorf("crawl timeout %d was accepted; a deadline must be positive", v)
			continue
		}
		msg := err.Error()
		for _, want := range []string{"MONITOR_CRAWL_TIMEOUT", "--crawl-timeout", strconv.Itoa(v)} {
			if !strings.Contains(msg, want) {
				t.Errorf("refusal %q does not name %q", msg, want)
			}
		}
	}

	if err := (Config{CrawlTimeout: 1}).validate(); err != nil {
		t.Errorf("a crawl timeout of 1 ms was refused: %v", err)
	}
}

// @spec ACQ-FAIL-023
func TestCrawlTimeoutDefaultsToTwoMinutes(t *testing.T) {
	field, ok := reflect.TypeOf(Config{}).FieldByName("CrawlTimeout")
	if !ok {
		t.Fatal("Config has no CrawlTimeout")
	}
	if tag := field.Tag.Get("conf"); !strings.Contains(tag, "default:120000,") {
		t.Errorf("CrawlTimeout's conf tag %q does not default to 120000 ms", tag)
	}
}
