package config

import (
	"errors"
	"fmt"
	"os"

	"github.com/ardanlabs/conf/v3"
)

const prefix = "MONITOR"

// Build identifies the running binary. Overwritten at link time by the
// Dockerfile's -X flag; "develop" is what a `go build` with no ldflags reports.
var Build = "develop"

// Config holds the runtime settings for the monitor.
type Config struct {
	// Per-store defaults. Can be overwritten by website
	DefaultDelay       int `conf:"default:5000,help:rest between crawls in milliseconds for stores that set no delay of their own"`
	DefaultMaxProducts int `conf:"default:6000,help:newest products crawled for stores that set no max_products of their own; 0 for the whole reachable catalogue"`

	// Data files
	StoresFile  string `conf:"default:config/stores.toml,help:TOML file naming each monitored store and the webhooks its alerts go to"`
	ProxiesFile string `conf:"default:config/proxies.txt,help:one proxy per line with optional basic auth; direct connections if absent"`

	// Internal stuff
	LogFormat string `conf:"default:text,help:log output format: text or json"`
	LogLevel  string `conf:"default:info,help:debug info warn or error; debug adds a line per poll"`

	// Application performance
	PageWorkers int `conf:"default:5,help:catalog pages fetched at once; each goes through its own proxy"`

	// Global rather than per store: a backstop against a crawl running for
	// minutes, not a tuning control, so one value serves every store.
	CrawlTimeout int `conf:"default:120000,help:longest one crawl may run in milliseconds before it ends with the pages it has read"`

	// Alert delivery. Global rather than per store because one webhook is
	// shared by every store naming it.
	WebhookMinInterval int `conf:"default:0,help:smallest gap in milliseconds between requests to one webhook; 0 paces by the allowance the webhook itself reports"`
}

// aliases maps former environment variable names to current ones.
var aliases = map[string]string{
	"MONITOR_DELAY":         "MONITOR_DEFAULT_DELAY",
	"MONITOR_MAX_PRODUCTS":  "MONITOR_DEFAULT_MAX_PRODUCTS",
	"MONITOR_WEBSITES_FILE": "MONITOR_STORES_FILE",
}

// Load resolves the monitor configuration from environment variables and flags.
func Load() (Config, error) {
	for old, current := range aliases {
		if os.Getenv(old) != "" {
			return Config{}, fmt.Errorf("%s has been renamed to %s; the old name is no longer read", old, current)
		}
	}

	var cfg Config
	help, err := conf.Parse(prefix, &cfg)
	if err != nil {
		if errors.Is(err, conf.ErrHelpWanted) {
			fmt.Println(help)
			return Config{}, err
		}
		return Config{}, err
	}
	if err := cfg.validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// validate refuses settings that parse but cannot work. Kept apart from Load,
// which reads the process's flags, so it can be exercised directly.
//
// @spec CFG-VALID-013
func (c Config) validate() error {
	if c.CrawlTimeout <= 0 {
		return fmt.Errorf("MONITOR_CRAWL_TIMEOUT (--crawl-timeout) is %d; want a positive number of milliseconds", c.CrawlTimeout)
	}
	return nil
}
