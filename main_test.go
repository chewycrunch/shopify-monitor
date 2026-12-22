package main

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func decodeRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var out []map[string]any
	dec := json.NewDecoder(buf)
	for dec.More() {
		var r map[string]any
		if err := dec.Decode(&r); err != nil {
			t.Fatalf("decode log record: %v", err)
		}
		out = append(out, r)
	}
	return out
}

func withMsg(records []map[string]any, msg string) []map[string]any {
	var out []map[string]any
	for _, r := range records {
		if r["msg"] == msg {
			out = append(out, r)
		}
	}
	return out
}

const (
	msgDirect   = "no proxies, using direct connections"
	msgNarrowed = "page concurrency narrowed to the proxy pool"
)

// @spec ACQ-PROXY-005, ACQ-PROXY-009
func TestReportProxyPool(t *testing.T) {
	tests := []struct {
		name          string
		poolSize      int
		pageWorkers   int
		wantDirect    bool
		wantNarrowed  bool
		wantEffective int
	}{
		{"empty pool", 0, 5, true, true, 1},
		{"pool narrower than configured", 3, 5, false, true, 3},
		{"pool as wide as configured", 5, 5, false, false, 0},
		{"pool wider than configured", 10, 5, false, false, 0},
		{"empty pool, configured serial", 0, 1, true, false, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, nil))

			reportProxyPool(log, "config/proxies.txt", tt.poolSize, tt.pageWorkers)
			records := decodeRecords(t, &buf)

			direct := withMsg(records, msgDirect)
			switch {
			case tt.wantDirect && len(direct) != 1:
				t.Errorf("got %d direct-connection reports, want 1", len(direct))
			case !tt.wantDirect && len(direct) != 0:
				t.Errorf("got %d direct-connection reports, want none", len(direct))
			case tt.wantDirect && direct[0]["path"] != "config/proxies.txt":
				t.Errorf("direct-connection report names %v, want the proxies file", direct[0]["path"])
			}

			narrowed := withMsg(records, msgNarrowed)
			switch {
			case tt.wantNarrowed && len(narrowed) != 1:
				t.Fatalf("got %d narrowed-concurrency reports, want 1", len(narrowed))
			case !tt.wantNarrowed && len(narrowed) != 0:
				t.Fatalf("got %d narrowed-concurrency reports, want none", len(narrowed))
			case tt.wantNarrowed:
				if narrowed[0]["configured"] != float64(tt.pageWorkers) {
					t.Errorf("report gives configured %v, want %d", narrowed[0]["configured"], tt.pageWorkers)
				}
				if narrowed[0]["effective"] != float64(tt.wantEffective) {
					t.Errorf("report gives effective %v, want %d", narrowed[0]["effective"], tt.wantEffective)
				}
			}
		})
	}
}

// A file of nothing but comments — what `task init` seeds — is the same
// condition as no file: an empty pool, not an error.
//
// @spec ACQ-PROXY-005
func TestLoadProxiesTreatsAnEmptyFileAsNoProxies(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "proxies.txt")
	if err := os.WriteFile(empty, []byte("# one proxy per line\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for name, path := range map[string]string{
		"empty file":   empty,
		"missing file": filepath.Join(dir, "absent.txt"),
	} {
		t.Run(name, func(t *testing.T) {
			pm, err := loadProxies(path)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if pm.Size() != 0 {
				t.Errorf("pool holds %d proxies, want 0", pm.Size())
			}
		})
	}
}
