package main

// UTC-week cache for the 1w oscillator status on OKX (native OKX 1W
// bars align to Beijing time; Liu's chart aligns to UTC Monday).
// Same cache file format as the Python scanner
// (weekly_cache_<source>_<coin>.json), so a cache built by either
// implementation is usable by the other. complete=true means OKX
// history is exhausted; until then the 1w osc_status is OMITTED
// (truncated history flips values — Python scanner rule).
// Backfill: up to 40 history-candles pages (100 x 1H) per cycle.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

const (
	okxHistoryURL          = "https://www.okx.com/api/v5/market/history-candles"
	weeklyBackfillPages    = 40
	weeklyBackfillSleep    = 150 * time.Millisecond
	weeklyCacheFilePattern = "weekly_cache_%s_%s.json"
)

type weeklyCache struct {
	Source    string     `json:"source"`
	InstID    string     `json:"inst_id"`
	Coin      string     `json:"coin"`
	Complete  bool       `json:"complete"`
	Weeks     []weekJSON `json:"weeks"`
	UpdatedAt string     `json:"updated_at,omitempty"`
}

type weekJSON struct {
	TS    int64   `json:"ts"`
	Open  float64 `json:"open"`
	High  float64 `json:"high"`
	Low   float64 `json:"low"`
	Close float64 `json:"close"`
	Vol   float64 `json:"vol"`
}

func barsToWeeks(bars []bar) []weekJSON {
	out := make([]weekJSON, len(bars))
	for i, b := range bars {
		out[i] = weekJSON{b.TS, b.Open, b.High, b.Low, b.Close, b.Vol}
	}
	return out
}

func weeksToBars(weeks []weekJSON) []bar {
	out := make([]bar, len(weeks))
	for i, w := range weeks {
		out[i] = bar{w.TS, w.Open, w.High, w.Low, w.Close, w.Vol}
	}
	return out
}

func mergeWeeks(weeks []bar, add []bar) []bar {
	merged := map[int64]bar{}
	for _, w := range weeks {
		merged[w.TS] = w
	}
	for _, w := range add {
		merged[w.TS] = w
	}
	out := make([]bar, 0, len(merged))
	for _, w := range merged {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].TS < out[j].TS })
	return out
}

// okxHistoryPage: one history-candles request, 1H, limit 100, bars
// older than after. Returns ascending bars (possibly empty).
func okxHistoryPage(instID string, after int64) ([]bar, error) {
	url := fmt.Sprintf("%s?instId=%s&bar=1H&limit=100&after=%d",
		okxHistoryURL, instID, after)
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}
		okxThrottle()
		req, _ := http.NewRequest("GET", url, nil)
		req.Header.Set("User-Agent", "fib-scanner-lite/1.0")
		resp, err := httpClient.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			lastErr = err
			continue
		}
		var payload struct {
			Code string     `json:"code"`
			Msg  string     `json:"msg"`
			Data [][]string `json:"data"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			lastErr = err
			continue
		}
		if payload.Code == "50011" || resp.StatusCode == 429 {
			lastErr = fmt.Errorf("rate limited")
			continue
		}
		if payload.Code != "0" {
			return nil, fmt.Errorf("OKX history error for %s: code=%s msg=%s",
				instID, payload.Code, payload.Msg)
		}
		bars := make([]bar, 0, len(payload.Data))
		for _, r := range payload.Data {
			if len(r) < 6 {
				continue
			}
			ts, err1 := strconv.ParseInt(r[0], 10, 64)
			if err1 != nil {
				continue
			}
			f := func(i int) float64 {
				v, _ := strconv.ParseFloat(r[i], 64)
				return v
			}
			bars = append(bars, bar{ts, f(1), f(2), f(3), f(4), f(5)})
		}
		sort.Slice(bars, func(i, j int) bool { return bars[i].TS < bars[j].TS })
		return bars, nil
	}
	return nil, fmt.Errorf("OKX history-candles failed for %s: %v", instID, lastErr)
}

// loadWeeklyCache reads the cache without touching the network.
func loadWeeklyCache(dir, symbol string) ([]bar, bool) {
	path := filepath.Join(dir,
		fmt.Sprintf(weeklyCacheFilePattern, "okx-swap", symbol))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	var cache weeklyCache
	if json.Unmarshal(data, &cache) != nil || cache.Weeks == nil {
		return nil, false
	}
	return weeksToBars(cache.Weeks), cache.Complete
}

// refreshWeeklyCache updates the UTC-week cache for one symbol using
// the already-fetched native 1h bars for the incremental merge, then
// backfills older history while incomplete. Never fails the cycle:
// on error it returns whatever weeks were cached. OKX only.
func refreshWeeklyCache(dir, symbol string, fresh1h []bar) ([]bar, bool) {
	instID := symbol + "-USDT-SWAP"
	path := filepath.Join(dir,
		fmt.Sprintf(weeklyCacheFilePattern, "okx-swap", symbol))
	cache := weeklyCache{Source: "okx-swap", InstID: instID, Coin: symbol}
	if data, err := os.ReadFile(path); err == nil {
		var loaded weeklyCache
		if json.Unmarshal(data, &loaded) == nil && loaded.Weeks != nil {
			cache = loaded
		}
	}
	weeks := weeksToBars(cache.Weeks)
	complete := cache.Complete

	// Incremental merge from fresh 1h bars. Skip the first aggregated
	// week when the fresh window starts mid-week: it is a partial
	// week and must not overwrite the cached complete one.
	if len(fresh1h) > 0 {
		newWeeks := aggregateUTCWeeks(fresh1h)
		if len(newWeeks) > 0 && fresh1h[0].TS > newWeeks[0].TS {
			newWeeks = newWeeks[1:]
		}
		if len(newWeeks) > 0 {
			// Gap fill if the scanner was down long enough that fresh
			// weeks no longer overlap the cache.
			if len(weeks) > 0 &&
				newWeeks[0].TS > weeks[len(weeks)-1].TS+weekMs {
				cursor := newWeeks[0].TS
				for p := 0; p < 20; p++ {
					old, err := okxHistoryPage(instID, cursor)
					if err != nil || len(old) == 0 ||
						old[len(old)-1].TS >= cursor {
						break
					}
					weeks = mergeWeeks(weeks, aggregateUTCWeeks(old))
					cursor = old[0].TS
					if old[0].TS <= weeks[0].TS {
						break
					}
					time.Sleep(weeklyBackfillSleep)
				}
			}
			weeks = mergeWeeks(weeks, newWeeks)
		}
	}

	// Backfill older history while incomplete.
	if !complete {
		oldest := time.Now().UnixMilli()
		if len(weeks) > 0 {
			oldest = weeks[0].TS
		}
		cursor := oldest
		for p := 0; p < weeklyBackfillPages; p++ {
			old, err := okxHistoryPage(instID, cursor)
			if err != nil {
				fmt.Printf("WARN weekly %s: %v\n", symbol, err)
				break
			}
			if len(old) == 0 {
				complete = true
				fmt.Printf("weekly %s: history exhausted, cache complete (%d weeks)\n",
					symbol, len(weeks))
				break
			}
			var fill []bar
			for _, w := range aggregateUTCWeeks(old) {
				if w.TS < oldest {
					fill = append(fill, w)
				}
			}
			if len(fill) > 0 {
				weeks = mergeWeeks(weeks, fill)
				oldest = weeks[0].TS
			}
			if old[0].TS >= cursor {
				break
			}
			cursor = old[0].TS
			time.Sleep(weeklyBackfillSleep)
		}
		if !complete {
			fmt.Printf("weekly %s: backfill in progress (%d weeks so far)\n",
				symbol, len(weeks))
		}
	}

	cache.Weeks = barsToWeeks(weeks)
	cache.Complete = complete
	cache.UpdatedAt = time.Now().In(cst).Format("2006-01-02T15:04:05-07:00")
	if data, err := json.MarshalIndent(cache, "", " "); err == nil {
		tmp := path + ".tmp"
		if os.WriteFile(tmp, data, 0o644) == nil {
			os.Rename(tmp, path)
		}
	}
	return weeks, complete
}
