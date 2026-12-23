// Package prices keeps the model price and context-window table current. It
// reads the tables in Anthropic's public documentation, remembers the result
// in the user's cache directory, and falls back to the table built into the
// model package.
package prices

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blakemcbride/ClaudeCodeTaskMonitor/internal/model"
)

const (
	pricingURL = "https://platform.claude.com/docs/en/about-claude/pricing.md"
	modelsURL  = "https://platform.claude.com/docs/en/models/overview.md"
	retryAfter = 10 * time.Minute
)

// Table is the current price table: the built-in figures, overlaid by those
// last fetched, overlaid by the user's settings.
type Table struct {
	PricingURL, ModelsURL string

	cache     string // file the fetched figures are kept in; "" for none
	overrides map[string]model.ModelInfo

	mu      sync.Mutex
	fetched map[string]model.ModelInfo
	merged  map[string]model.ModelInfo // replaced, never modified
}

// CachePath is the default place to remember fetched figures.
func CachePath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "ccmon", "models.json")
}

// New starts from the built-in table and whatever an earlier run fetched.
func New(cache string, overrides map[string]model.ModelInfo) *Table {
	t := &Table{PricingURL: pricingURL, ModelsURL: modelsURL, cache: cache, overrides: overrides}
	var saved map[string]model.ModelInfo
	if b, err := os.ReadFile(cache); err == nil && json.Unmarshal(b, &saved) != nil {
		saved = nil
	}
	t.set(saved)
	return t
}

// set adds newly fetched figures. Models no longer listed keep their last
// known figures, and a missing context size keeps the earlier one.
func (t *Table) set(found map[string]model.ModelInfo) map[string]model.ModelInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	fetched, merged := map[string]model.ModelInfo{}, map[string]model.ModelInfo{}
	for id, m := range t.fetched {
		fetched[id] = m
	}
	for id, m := range found {
		if m.Context == 0 {
			m.Context = fetched[id].Context
		}
		fetched[id] = m
	}
	for id, m := range model.DefaultModels {
		merged[id] = m
	}
	for id, m := range fetched {
		if m.Context == 0 {
			m.Context = merged[id].Context
		}
		merged[id] = m
	}
	for id, m := range t.overrides {
		merged[id] = m
	}
	t.fetched, t.merged = fetched, merged
	return fetched
}

// Models returns the current table. The caller must not modify it.
func (t *Table) Models() map[string]model.ModelInfo {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.merged
}

var client = &http.Client{Timeout: 20 * time.Second}

func get(url string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "ccmon")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return string(b), err
}

// Fetch reads the published tables. On any failure the earlier figures stand;
// without the context sizes, the prices are still used.
func (t *Table) Fetch() error {
	page, err := get(t.PricingURL)
	if err != nil {
		return err
	}
	found := parsePrices(page)
	if len(found) == 0 {
		return errors.New("no prices found in " + t.PricingURL)
	}
	page, ctxErr := get(t.ModelsURL)
	if ctxErr == nil {
		sizes := parseContexts(page)
		if len(sizes) == 0 {
			ctxErr = errors.New("no context sizes found in " + t.ModelsURL)
		}
		for id, m := range found {
			m.Context = sizes[id]
			found[id] = m
		}
	}
	return errors.Join(ctxErr, t.save(t.set(found)))
}

func (t *Table) save(m map[string]model.ModelInfo) error {
	if t.cache == "" {
		return nil
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(t.cache), 0o755); err != nil {
		return err
	}
	tmp := t.cache + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, t.cache)
}

// Run fetches now and then on a timer until stop is closed, trying again
// sooner after a failure.
func (t *Table) Run(stop <-chan struct{}, every time.Duration) {
	for {
		wait := every
		if t.Fetch() != nil {
			wait = min(every, retryAfter)
		}
		select {
		case <-stop:
			return
		case <-time.After(wait):
		}
	}
}

var (
	nameRE  = regexp.MustCompile(`^\[?Claude ([A-Z][a-z]+) (\d+(?:\.\d+)?)(?:[^\d.]|$)`)
	priceRE = regexp.MustCompile(`\$(\d+(?:\.\d+)?)`)
	sizeRE  = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([KkMm])\b`)
)

// modelID turns "Claude Opus 5.6 (note)" into "claude-opus-5-6".
func modelID(name string) string {
	m := nameRE.FindStringSubmatch(name)
	if m == nil {
		return ""
	}
	return "claude-" + strings.ToLower(m[1]) + "-" + strings.ReplaceAll(m[2], ".", "-")
}

// eachRow calls fn for every row of each Markdown table that has a column
// whose heading contains each of the wanted words. The cells passed are the
// first one and then the wanted ones, in order.
func eachRow(page string, want []string, fn func(cells []string)) {
	var cols []int // nil outside a matching table
	inTable := false
	for _, line := range strings.Split(page, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			inTable, cols = false, nil
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if !inTable {
			inTable = true
			cols = findColumns(cells, want)
			continue
		}
		if cols == nil {
			continue
		}
		row := []string{cells[0]}
		for _, c := range cols {
			if c < len(cells) {
				row = append(row, cells[c])
			}
		}
		if len(row) == len(want)+1 {
			fn(row)
		}
	}
}

func findColumns(header, want []string) []int {
	var cols []int
	for _, w := range want {
		for i, h := range header {
			if i > 0 && strings.Contains(strings.ToLower(h), w) {
				cols = append(cols, i)
				break
			}
		}
	}
	if len(cols) != len(want) {
		return nil
	}
	return cols
}

// parsePrices reads the model pricing table. A model listed twice is priced
// by prompt length; the first row, for shorter prompts, is used.
func parsePrices(page string) map[string]model.ModelInfo {
	out := map[string]model.ModelInfo{}
	eachRow(page, []string{"input", "5m cache", "1h cache", "cache hits", "output"}, func(c []string) {
		id := modelID(c[0])
		if _, seen := out[id]; id == "" || seen {
			return
		}
		var p [5]float64
		for i := range p {
			m := priceRE.FindStringSubmatch(c[i+1])
			if m == nil {
				return
			}
			p[i], _ = strconv.ParseFloat(m[1], 64)
		}
		out[id] = model.ModelInfo{Input: p[0], CacheWrite5m: p[1], CacheWrite1h: p[2], CacheRead: p[3], Output: p[4]}
	})
	return out
}

// parseContexts reads the context window sizes, in tokens.
func parseContexts(page string) map[string]int64 {
	out := map[string]int64{}
	eachRow(page, []string{"context window"}, func(c []string) {
		id, m := modelID(c[0]), sizeRE.FindStringSubmatch(c[1])
		if id == "" || m == nil {
			return
		}
		n, _ := strconv.ParseFloat(m[1], 64)
		if strings.EqualFold(m[2], "m") {
			n *= 1000
		}
		out[id] = int64(n * 1000)
	})
	return out
}
