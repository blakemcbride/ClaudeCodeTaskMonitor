package prices

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/blakemcbride/ClaudeCodeTaskMonitor/internal/model"
)

const pricing = `# Pricing

| Model | Base input tokens | 5m cache writes | 1h cache writes | Cache hits and refreshes | Output tokens |
| :---- | :---- | :---- | :---- | :---- | :---- |
| Claude Test 9.1 ([limited](https://example.com)) | $4 / MTok | $5 / MTok | $8 / MTok | $0.20 / MTok<sup>1</sup> | $20 / MTok |
| Claude Test 9 | $3 / MTok | $3.75 / MTok | $6 / MTok | $0.30 / MTok | $15 / MTok |
| Claude Tiny 9.1 (for prompts up to 100,000 tokens) | $0.10 / MTok | $0.125 / MTok | $0.20 / MTok | $0.01 / MTok | $0.50 / MTok |
| Claude Tiny 9.1 (for prompts over 100,000 tokens) | $0.50 / MTok | $0.625 / MTok | $1 / MTok | $0.05 / MTok | $2.50 / MTok |
| Claude Broken 1 | contact us | | | | |

| Model | Batch input | Batch output |
| :---- | :---- | :---- |
| Claude Test 9.1 | $2 / MTok | $10 / MTok |
`

const overview = `
| Feature | Claude Test 9.1 |
| :---- | :---- |
| Context window | 1M tokens |

| Model | Capabilities: Context window | Capabilities: Max output |
| :---- | :---- | :---- |
| [Claude Test 9.1](https://example.com) | 1M tokens | 128K tokens |
| Claude Test 9 (retired) | 200K tokens | 64K tokens |
`

func serve(t *testing.T, tbl *Table, pages map[string]string) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := pages[r.URL.Path]; ok {
			w.Write([]byte(p))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(s.Close)
	tbl.PricingURL, tbl.ModelsURL = s.URL+"/p", s.URL+"/m"
}

func TestFetchAndCache(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "sub", "models.json")
	mine := map[string]model.ModelInfo{"claude-test-9": {Input: 99}}
	tbl := New(cache, mine)
	serve(t, tbl, map[string]string{"/p": pricing, "/m": overview})
	if err := tbl.Fetch(); err != nil {
		t.Fatal(err)
	}
	// A second table sees the same figures from the cache alone.
	for _, m := range []map[string]model.ModelInfo{tbl.Models(), New(cache, mine).Models()} {
		if got, want := m["claude-test-9-1"], (model.ModelInfo{Input: 4, CacheWrite5m: 5, CacheWrite1h: 8, CacheRead: 0.2, Output: 20, Context: 1_000_000}); got != want {
			t.Fatalf("got %+v", got)
		}
		if m["claude-tiny-9-1"].Input != 0.10 {
			t.Fatalf("the short-prompt price should be used: %+v", m["claude-tiny-9-1"])
		}
		if m["claude-test-9"].Input != 99 {
			t.Fatal("the settings file must win")
		}
		if _, ok := m["claude-broken-1"]; ok {
			t.Fatal("a row without prices must be skipped")
		}
		if m["claude-haiku-4-5"] != model.DefaultModels["claude-haiku-4-5"] {
			t.Fatal("built-in models must remain")
		}
	}
}

func TestFailuresKeepEarlierFigures(t *testing.T) {
	tbl := New("", nil)
	serve(t, tbl, map[string]string{"/p": pricing, "/m": overview})
	if err := tbl.Fetch(); err != nil {
		t.Fatal(err)
	}
	want := tbl.Models()["claude-test-9-1"]
	for _, pages := range []map[string]string{
		{},
		{"/p": "redesigned", "/m": overview},
		{"/p": pricing, "/m": "redesigned"},
	} {
		serve(t, tbl, pages)
		if tbl.Fetch() == nil {
			t.Fatal("expected an error")
		}
		if got := tbl.Models()["claude-test-9-1"]; got != want {
			t.Fatalf("got %+v", got)
		}
	}
}
