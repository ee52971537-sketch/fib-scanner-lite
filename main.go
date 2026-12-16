// fib-scanner-lite: Liu's Fibonacci framework scanner, Go rewrite.
//
// Single static binary, stdlib only. Binance or OKX USDT perpetuals
// (DATASOURCE=okx-swap or -datasource okx-swap; default binance-swap),
// confirmed
// mode only (the mode Liu runs), 11 timeframes, one cycle every
// 5 minutes. Modes: -serve (built-in dashboard website + scanner
// loop, fib.html embedded), -loop (scanner only), -once (single
// cycle, for cron). Writes dashboard_snapshot.json in -dir, in the
// same shape the Python scanner writes, including the oscillator /
// RSI / money-flow status row (osc.go) and the white-line/moon-bay
// snapshot (rk.go). Settings (datasource, symbols, confirmed-mode
// pause) persist in config.json in -dir; see server.go.
//
// Algorithm is a faithful port of scanner.py (fib-scanner repo):
// swing state machine lookback 50, transition-only run resets, levels
// from the confirmed range, framework = deepest of 78.6/61.8/50 touched
// (tolerance band) after the end anchor, touch count = bars whose raw
// [low,high] contains the exact framework line (forming bar included),
// profit % fixed from framework line to targets, 3-line judgment.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	lookback    = 50
	minBars     = 101
	fibWindow   = 300 // bars the Fib computation sees
	fetchWindow = 1000
	synthFetch  = 900 // 15m/1h deep fetch for 45m/3h synthesis
	synthWindow = 360 // synthesis source's own Fib window
	pollSecs    = 300
	klinesURL   = "https://fapi.binance.com/fapi/v1/klines"
	okxURL      = "https://www.okx.com/api/v5/market/candles"
)

// Datasource is "binance-swap" (default) or "okx-swap", held in the
// app config (server.go): -datasource flag / DATASOURCE env override
// config.json. OKX is for hosts Binance geo-blocks (e.g. EUserv DE);
// Binance for hosts OKX blocks (e.g. Switched FR).
var symbols = []string{"BTC", "ETH", "NVDA", "SOL", "XAU", "TSLA"}

type timeframe struct {
	name     string
	interval string // Binance interval; "" = synthesized
	okxBar   string // OKX bar (case differs: 1H/1D/1W); "" = synthesized
	periodMs int64
	src      string // synthesis source tf
}

var timeframes = []timeframe{
	{"5m", "5m", "5m", 5 * 60 * 1000, ""},
	{"15m", "15m", "15m", 15 * 60 * 1000, ""},
	{"30m", "30m", "30m", 30 * 60 * 1000, ""},
	{"45m", "", "", 45 * 60 * 1000, "15m"},
	{"1h", "1h", "1H", 60 * 60 * 1000, ""},
	{"2h", "2h", "2H", 2 * 60 * 60 * 1000, ""},
	{"3h", "", "", 3 * 60 * 60 * 1000, "1h"},
	{"4h", "4h", "4H", 4 * 60 * 60 * 1000, ""},
	{"1d", "1d", "1D", 24 * 60 * 60 * 1000, ""},
	{"1w", "1w", "1W", 7 * 24 * 60 * 60 * 1000, ""},
	{"1M", "1M", "1M", 30 * 24 * 60 * 60 * 1000, ""},
}

var levelNames = []string{"78.6%", "61.8%", "50%", "38.2%", "23.6%"}
var levelFactors = map[string]float64{
	"78.6%": 0.236, "61.8%": 0.382, "50%": 0.5, "38.2%": 0.618, "23.6%": 0.764,
}
var firstTarget = map[string]string{
	"78.6%": "50%", "61.8%": "38.2%", "50%": "23.6%", "38.2%": "23.6%",
}
var depthRank = map[string]int{
	"78.6%": 5, "61.8%": 4, "50%": 3, "38.2%": 2, "23.6%": 1,
}

var cst = time.FixedZone("CST", 8*3600)

func iso(tsMs int64) string {
	return time.UnixMilli(tsMs).In(cst).Format("2006-01-02T15:04:05-07:00")
}

// ---------------------------------------------------------------- bars

type bar struct {
	TS                     int64
	Open, High, Low, Close float64
	Vol                    float64
}

var httpClient = &http.Client{Timeout: 15 * time.Second}

func fetchBars(datasource, symbol string, tf timeframe, limit int) ([]bar, error) {
	if datasource == "okx-swap" {
		return fetchOKXBars(symbol, tf, limit)
	}
	return fetchBinanceBars(symbol, tf.interval, limit)
}

func fetchBinanceBars(symbol, interval string, limit int) ([]bar, error) {
	url := fmt.Sprintf("%s?symbol=%sUSDT&interval=%s&limit=%d",
		klinesURL, symbol, interval, limit)
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Second)
		}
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
		var rows [][]json.RawMessage
		if err := json.Unmarshal(body, &rows); err != nil {
			// error shape {"code":-1121,"msg":"Invalid symbol."}
			var e struct {
				Code int    `json:"code"`
				Msg  string `json:"msg"`
			}
			json.Unmarshal(body, &e)
			return nil, fmt.Errorf("Binance error for %sUSDT %s: code=%d msg=%s",
				symbol, interval, e.Code, e.Msg)
		}
		bars := make([]bar, 0, len(rows))
		for _, r := range rows {
			if len(r) < 6 {
				continue
			}
			ts, _ := strconv.ParseInt(string(r[0]), 10, 64)
			f := func(i int) float64 {
				v, _ := strconv.ParseFloat(strings.Trim(string(r[i]), `"`), 64)
				return v
			}
			bars = append(bars, bar{ts, f(1), f(2), f(3), f(4), f(5)})
		}
		sort.Slice(bars, func(i, j int) bool { return bars[i].TS < bars[j].TS })
		return bars, nil
	}
	return nil, fmt.Errorf("Binance request failed for %sUSDT %s: %v",
		symbol, interval, lastErr)
}

// OKX public candles: instId BTC-USDT-SWAP, rows newest-first string
// arrays [ts,o,h,l,c,vol,...], max 300/page. Paginate backwards with
// after=<oldest ts> (returns bars OLDER than ts; verified in scanner.py).
// Rate limit is 20 req/2s per IP, so request starts are spaced 110ms
// globally; a 50011/429 reply backs off and retries.
var okxMu sync.Mutex
var okxNext time.Time

func okxThrottle() {
	okxMu.Lock()
	now := time.Now()
	if okxNext.After(now) {
		time.Sleep(okxNext.Sub(now))
		now = time.Now()
	}
	okxNext = now.Add(110 * time.Millisecond)
	okxMu.Unlock()
}

func fetchOKXPage(instID, okxBar string, after int64) ([]bar, error) {
	url := fmt.Sprintf("%s?instId=%s&bar=%s&limit=300", okxURL, instID, okxBar)
	if after > 0 {
		url += fmt.Sprintf("&after=%d", after)
	}
	var lastErr error
	for attempt := 0; attempt < 6; attempt++ {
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
			return nil, fmt.Errorf("OKX error for %s %s: code=%s msg=%s",
				instID, okxBar, payload.Code, payload.Msg)
		}
		bars := make([]bar, 0, len(payload.Data))
		for _, r := range payload.Data {
			if len(r) < 6 {
				continue
			}
			ts, err1 := strconv.ParseInt(r[0], 10, 64)
			f := func(i int) float64 {
				v, _ := strconv.ParseFloat(r[i], 64)
				return v
			}
			if err1 != nil {
				continue
			}
			bars = append(bars, bar{ts, f(1), f(2), f(3), f(4), f(5)})
		}
		sort.Slice(bars, func(i, j int) bool { return bars[i].TS < bars[j].TS })
		return bars, nil
	}
	return nil, fmt.Errorf("OKX request failed for %s %s: %v", instID, okxBar, lastErr)
}

func fetchOKXBars(symbol string, tf timeframe, limit int) ([]bar, error) {
	instID := symbol + "-USDT-SWAP"
	bars, err := fetchOKXPage(instID, tf.okxBar, 0)
	if err != nil {
		return nil, err
	}
	for len(bars) < limit && len(bars) > 0 {
		oldest := bars[0].TS
		more, err := fetchOKXPage(instID, tf.okxBar, oldest)
		if err != nil {
			return nil, err
		}
		if len(more) == 0 || more[len(more)-1].TS >= oldest {
			break
		}
		merged := map[int64]bar{}
		for _, b := range more {
			merged[b.TS] = b
		}
		for _, b := range bars {
			merged[b.TS] = b
		}
		bars = bars[:0]
		for _, b := range merged {
			bars = append(bars, b)
		}
		sort.Slice(bars, func(i, j int) bool { return bars[i].TS < bars[j].TS })
	}
	if len(bars) > limit {
		bars = bars[len(bars)-limit:]
	}
	return bars, nil
}

// aggregateBars: UTC-aligned aggregation, port of scanner.py aggregate_bars.
func aggregateBars(src []bar, periodMs int64) []bar {
	if len(src) == 0 {
		return nil
	}
	type group struct {
		key  int64
		bars []bar
	}
	var groups []*group
	byKey := map[int64]*group{}
	for _, b := range src {
		key := (b.TS / periodMs) * periodMs
		g := byKey[key]
		if g == nil {
			g = &group{key: key}
			byKey[key] = g
			groups = append(groups, g)
		}
		g.bars = append(g.bars, b)
	}
	srcPeriod := periodMs
	if len(src) > 1 {
		srcPeriod = src[1].TS - src[0].TS
	}
	var out []bar
	for idx, g := range groups {
		if idx == 0 && int64(len(g.bars))*srcPeriod < periodMs && len(groups) > 1 {
			continue // leading cut-off fragment
		}
		agg := bar{TS: g.bars[0].TS, Open: g.bars[0].Open,
			High: g.bars[0].High, Low: g.bars[0].Low}
		for _, b := range g.bars {
			agg.High = math.Max(agg.High, b.High)
			agg.Low = math.Min(agg.Low, b.Low)
			agg.Close = b.Close
			agg.Vol += b.Vol
		}
		out = append(out, agg)
	}
	return out
}

// ---------------------------------------------------------------- fib core

type level struct {
	Name         string   `json:"name"`
	Price        float64  `json:"price"`
	Tol          float64  `json:"tol"`
	ProfitMaxPct *float64 `json:"profit_max_pct,omitempty"`
	ProfitMinPct *float64 `json:"profit_min_pct,omitempty"`
}

type fibResult struct {
	Status      string
	Reason      string
	Top, Bottom float64
	Start, End  float64
	Levels      []level
	Price       float64
	PriceTime   string
	SwingID     *string
	EndAnchorTS int64
	HasAnchor   bool
}

// computeFib: swing state machine (lookback 50), confirmed range only.
// Port of scanner.py compute_fib with modes={live:false, confirmed:true}.
func computeFib(bars []bar) fibResult {
	res := fibResult{Status: "warming_up"}
	if len(bars) < minBars {
		res.Reason = fmt.Sprintf("only %d bars (< %d)", len(bars), minBars)
		return res
	}
	state := -1 // -1 unknown, 0 swing-high, 1 swing-low
	var topRun, bottomRun float64
	topIdx, bottomIdx := -1, -1
	var lastFlipTS int64
	hasFlip := false
	sawTop, sawBottom := false, false
	for i := range bars {
		h, l := bars[i].High, bars[i].Low
		if i >= lookback {
			j := i - lookback
			sHigh, sLow := bars[i-lookback+1].High, bars[i-lookback+1].Low
			for _, b := range bars[i-lookback+1 : i+1] {
				sHigh = math.Max(sHigh, b.High)
				sLow = math.Min(sLow, b.Low)
			}
			newState := state
			if bars[j].High > sHigh {
				newState = 0
			} else if bars[j].Low < sLow {
				newState = 1
			}
			if newState != state {
				if newState == 0 && state == 1 {
					topRun, topIdx = bars[j].High, j
					lastFlipTS, hasFlip = bars[j].TS, true
					sawTop = true
				} else if newState == 1 && state == 0 {
					bottomRun, bottomIdx = bars[j].Low, j
					lastFlipTS, hasFlip = bars[j].TS, true
					sawBottom = true
				}
				state = newState
			}
		}
		if topIdx >= 0 && h > topRun {
			topRun, topIdx = h, i
		}
		if bottomIdx >= 0 && l < bottomRun {
			bottomRun, bottomIdx = l, i
		}
	}
	if hasFlip {
		s := strconv.FormatInt(lastFlipTS, 10)
		res.SwingID = &s
	}
	if !(sawTop && sawBottom) {
		res.Reason = fmt.Sprintf("missing flip in window: top=%v bottom=%v",
			sawTop, sawBottom)
		return res
	}
	// two anchors: start = earliest-in-time, end = diagonal opposite
	start, end := topRun, bottomRun
	if bottomIdx < topIdx {
		start, end = bottomRun, topRun
	}
	span := end - start
	levels := make([]level, 0, len(levelNames))
	for _, name := range levelNames {
		levels = append(levels, level{Name: name,
			Price: start + span*levelFactors[name]})
	}
	prices := make([]float64, len(levels))
	for i, lv := range levels {
		prices[i] = lv.Price
	}
	sort.Float64s(prices)
	for i := range levels {
		best := math.Inf(1)
		for _, q := range prices {
			if q != levels[i].Price {
				best = math.Min(best, math.Abs(levels[i].Price-q))
			}
		}
		if !math.IsInf(best, 1) {
			levels[i].Tol = best / 2
		}
	}
	byName := map[string]float64{}
	for _, lv := range levels {
		byName[lv.Name] = lv.Price
	}
	p236 := byName["23.6%"]
	for i := range levels {
		name := levels[i].Name
		if name != "78.6%" && name != "61.8%" && name != "50%" {
			continue
		}
		p := levels[i].Price
		if p == 0 {
			continue
		}
		maxPct := math.Abs(p236-p) / p
		levels[i].ProfitMaxPct = &maxPct
		if first, ok := firstTarget[name]; ok {
			minPct := math.Abs(byName[first]-p) / p
			levels[i].ProfitMinPct = &minPct
		}
	}
	res.Status = "ok"
	res.Top, res.Bottom = topRun, bottomRun
	res.Start, res.End = start, end
	res.Levels = levels
	res.Price = bars[len(bars)-1].Close
	res.PriceTime = iso(bars[len(bars)-1].TS)
	res.EndAnchorTS = bars[topIdx].TS
	if bars[bottomIdx].TS > res.EndAnchorTS {
		res.EndAnchorTS = bars[bottomIdx].TS
	}
	res.HasAnchor = true
	return res
}

func detectTouches(fib fibResult) []string {
	out := []string{}
	if fib.Status != "ok" {
		return out
	}
	for _, lv := range fib.Levels {
		if math.Abs(fib.Price-lv.Price) <= lv.Tol {
			out = append(out, lv.Name)
		}
	}
	return out
}

func barTouchedLevels(b bar, levels []level) []string {
	var out []string
	for _, lv := range levels {
		if b.Low <= lv.Price+lv.Tol && b.High >= lv.Price-lv.Tol {
			out = append(out, lv.Name)
		}
	}
	return out
}

// ---------------------------------------------------------------- swing

type swing struct {
	Symbol              string       `json:"symbol,omitempty"`
	TF                  string       `json:"tf,omitempty"`
	SwingID             *string      `json:"swing_id,omitempty"`
	DeepestLevel        string       `json:"deepest_level"`
	DeepestTouchPrice   float64      `json:"deepest_touch_price"`
	DeepestTouchTime    string       `json:"deepest_touch_time"`
	DeepestLevelPrice   float64      `json:"deepest_level_price"`
	FrameworkTouched    bool         `json:"framework_touched"`
	FrameworkTouchCount int          `json:"framework_touch_count"`
	FarthestLevel       string       `json:"farthest_level"`
	FarthestLevelPrice  float64      `json:"farthest_level_price"`
	MovementDesc        string       `json:"movement_desc"`
	Path                [][2]float64 `json:"path"`
	MaxTarget           float64      `json:"max_target"`
	MinTarget           *float64     `json:"min_target"`
	MinTargetLevel      *string      `json:"min_target_level"`
	CurrentPrice        float64      `json:"current_price"`
	ProfitMaxPct        float64      `json:"profit_max_pct"`
	ProfitMinPct        *float64     `json:"profit_min_pct"`
	OscStatus           *oscStatus   `json:"osc_status,omitempty"`
	fwStartTS           int64        // framework start (first deepest touch), not serialized
	fwFarTS             int64        // orange-dot bar (path extreme), 0 = none, not serialized
}

// swingState: port of swing_state_from_bars + _mode_swing (display fields).
// bars is the full fetched series; fib was computed on its last 300.
func swingState(bars []bar, fib fibResult, generatedAt string) *swing {
	if fib.Status != "ok" || fib.SwingID == nil || !fib.HasAnchor {
		return nil
	}
	cutoff := fib.EndAnchorTS
	byName := map[string]float64{}
	for _, lv := range fib.Levels {
		byName[lv.Name] = lv.Price
	}
	p236 := byName["23.6%"]

	// Pass 1: deepest level touched (tolerance band) after end anchor.
	deepestRank := 0
	deepest := ""
	var deepestTouchTS int64
	lastTouchTS := map[string]int64{}
	for _, b := range bars {
		if b.TS <= cutoff {
			continue
		}
		touched := barTouchedLevels(b, fib.Levels)
		if len(touched) == 0 {
			continue
		}
		for _, name := range touched {
			lastTouchTS[name] = b.TS
		}
		if r := depthRank[touched[0]]; r > deepestRank {
			deepestRank = r
			deepest = touched[0]
			deepestTouchTS = b.TS
		}
	}
	// Only 78.6/61.8/50 can be a framework level.
	if deepest != "78.6%" && deepest != "61.8%" && deepest != "50%" {
		return nil
	}
	fwPrice := byName[deepest]
	// Touch count: bars whose raw [low,high] contains the exact line,
	// forming bar included, strictly after end anchor.
	touchCount := 0
	for _, b := range bars {
		if b.TS <= cutoff {
			continue
		}
		if b.Low <= fwPrice && fwPrice <= b.High {
			touchCount++
		}
	}
	// Pass 2: farthest level in the current leg (since last deepest touch).
	legStart := lastTouchTS[deepest]
	farthestRank, farthest := deepestRank, deepest
	for _, b := range bars {
		if b.TS < legStart || b.TS <= cutoff {
			continue
		}
		touched := barTouchedLevels(b, fib.Levels)
		if len(touched) == 0 {
			continue
		}
		if r := depthRank[touched[len(touched)-1]]; r < farthestRank {
			farthestRank = r
			farthest = touched[len(touched)-1]
		}
	}
	farthestPrice := byName[farthest]
	nearest, bestDist := deepest, math.Inf(1)
	for _, lv := range fib.Levels {
		if d := math.Abs(lv.Price - fib.Price); d < bestDist {
			bestDist, nearest = d, lv.Name
		}
	}
	moveClause := "还没离开"
	if farthestPrice > fwPrice {
		moveClause = "最高到 " + farthest
	} else if farthestPrice < fwPrice {
		moveClause = "最低到 " + farthest
	}
	// Price path from framework start, capped at 120 points.
	var pathBars []bar
	for _, b := range bars {
		if b.TS >= deepestTouchTS {
			pathBars = append(pathBars, b)
		}
	}
	if len(pathBars) > 120 {
		n := len(pathBars)
		seen := map[int]bool{}
		var idx []int
		for i := 0; i < 120; i++ {
			k := int(math.Round(float64(i) * float64(n-1) / 119))
			if !seen[k] {
				seen[k] = true
				idx = append(idx, k)
			}
		}
		sort.Ints(idx)
		down := make([]bar, 0, len(idx))
		for _, k := range idx {
			down = append(down, pathBars[k])
		}
		pathBars = down
	}
	path := make([][2]float64, 0, len(pathBars))
	for _, b := range pathBars {
		path = append(path, [2]float64{float64(b.TS), math.Round(b.Close*100) / 100})
	}
	// Orange dot: same rule as fib.html svgPathChart — extreme close
	// in path toward the farthest level, only when it moved off the
	// framework level. Computed on the (possibly downsampled) path
	// so the RK dot is the exact same bar as the path chart's.
	var fwFarTS int64
	if farthestPrice != fwPrice && len(path) > 0 {
		ext, extTS := path[0][1], int64(path[0][0])
		for _, pt := range path[1:] {
			if farthestPrice > fwPrice {
				if pt[1] > ext {
					ext, extTS = pt[1], int64(pt[0])
				}
			} else if pt[1] < ext {
				ext, extTS = pt[1], int64(pt[0])
			}
		}
		fwFarTS = extTS
	}
	// Touch price/time: live if price is touching the deepest level now.
	touchPrice, touchTime := fwPrice, iso(deepestTouchTS)
	for _, name := range detectTouches(fib) {
		if name == deepest {
			touchPrice, touchTime = fib.Price, generatedAt
		}
	}
	sw := &swing{
		DeepestLevel:        deepest,
		DeepestTouchPrice:   touchPrice,
		DeepestTouchTime:    touchTime,
		DeepestLevelPrice:   fwPrice,
		FrameworkTouched:    touchCount > 0,
		FrameworkTouchCount: touchCount,
		FarthestLevel:       farthest,
		FarthestLevelPrice:  farthestPrice,
		MovementDesc:        fmt.Sprintf("从 %s 出发，%s，现价在 %s 附近", deepest, moveClause, nearest),
		Path:                path,
		fwStartTS:           deepestTouchTS,
		fwFarTS:             fwFarTS,
		MaxTarget:           p236,
		CurrentPrice:        fib.Price,
	}
	if first, ok := firstTarget[deepest]; ok {
		mt := byName[first]
		sw.MinTarget = &mt
		sw.MinTargetLevel = &first
	}
	for _, lv := range fib.Levels {
		if lv.Name == deepest && lv.ProfitMaxPct != nil {
			sw.ProfitMaxPct = *lv.ProfitMaxPct
			sw.ProfitMinPct = lv.ProfitMinPct
		}
	}
	return sw
}

// ---------------------------------------------------------------- judgment

type judgment struct {
	UpCount    int      `json:"up_count"`
	UpTFs      []string `json:"up_tfs"`
	DownCount  int      `json:"down_count"`
	DownTFs    []string `json:"down_tfs"`
	LargeTrend *string  `json:"large_trend"`
	SmallTrend *string  `json:"small_trend"`
}

func computeJudgment(tfs []tfEntry) *judgment {
	type fw struct{ tf, trend string }
	var fws []fw
	for _, e := range tfs {
		if e.Swing == nil {
			continue
		}
		dl := e.Swing.DeepestLevel
		if dl != "78.6%" && dl != "61.8%" && dl != "50%" {
			continue
		}
		lv, mt := e.Swing.DeepestLevelPrice, e.Swing.MaxTarget
		if mt == lv {
			continue
		}
		trend := "down"
		if mt > lv {
			trend = "up"
		}
		fws = append(fws, fw{e.TF, trend})
	}
	if len(fws) == 0 {
		return nil
	}
	j := &judgment{UpTFs: []string{}, DownTFs: []string{}}
	largeUp, largeDown := 0, 0
	for _, f := range fws {
		if f.trend == "up" {
			j.UpTFs = append(j.UpTFs, f.tf)
		} else {
			j.DownTFs = append(j.DownTFs, f.tf)
		}
		if f.tf == "5m" {
			t := f.trend
			j.SmallTrend = &t
		} else if f.trend == "up" {
			largeUp++
		} else {
			largeDown++
		}
	}
	j.UpCount, j.DownCount = len(j.UpTFs), len(j.DownTFs)
	if largeUp+largeDown > 0 && largeUp != largeDown {
		t := "down"
		if largeUp > largeDown {
			t = "up"
		}
		j.LargeTrend = &t
	}
	return j
}

// ---------------------------------------------------------------- snapshot

type tfEntry struct {
	TF              string      `json:"tf"`
	Status          string      `json:"status"`
	UpdatedAt       string      `json:"updated_at"`
	Bars            int         `json:"bars,omitempty"`
	Reason          string      `json:"reason,omitempty"`
	Top             *float64    `json:"top,omitempty"`
	Bottom          *float64    `json:"bottom,omitempty"`
	StartPrice      *float64    `json:"start_price,omitempty"`
	EndPrice        *float64    `json:"end_price,omitempty"`
	Levels          []level     `json:"levels,omitempty"`
	Touched         []string    `json:"touched,omitempty"`
	SwingID         *string     `json:"swing_id,omitempty"`
	Swing           *swing      `json:"swing"`
	SwingConfirmed  *swing      `json:"swing_confirmed"`
	SwingLive       *swing      `json:"swing_live"`
	LevelsConfirmed []level     `json:"levels_confirmed"`
	LevelsLive      []level     `json:"levels_live"`
	TopConfirmed    *float64    `json:"top_confirmed"`
	BottomConfirmed *float64    `json:"bottom_confirmed"`
	TopLive         *float64    `json:"top_live"`
	BottomLive      *float64    `json:"bottom_live"`
	RadiusKeltner   *rkSnapshot `json:"radius_keltner,omitempty"`
}

type symEntry struct {
	Symbol            string    `json:"symbol"`
	InstID            string    `json:"instId"`
	Exchange          string    `json:"exchange"`
	InstrumentType    string    `json:"instrument_type"`
	Status            string    `json:"status,omitempty"`
	Price             *float64  `json:"price"`
	PriceTime         string    `json:"price_time"`
	Timeframes        []tfEntry `json:"timeframes"`
	Judgment          *judgment `json:"judgment"`
	JudgmentLive      *judgment `json:"judgment_live"`
	JudgmentConfirmed *judgment `json:"judgment_confirmed"`
}

type snapshot struct {
	GeneratedAt   string `json:"generated_at"`
	GeneratedAtTS int64  `json:"generated_at_ts"`
	Scanner       struct {
		Status           string  `json:"status"`
		LastCheck        string  `json:"last_check"`
		NextCheck        string  `json:"next_check"`
		LastError        *string `json:"last_error"`
		PollIntervalSecs int     `json:"poll_interval_secs"`
	} `json:"scanner"`
	Watchlist  []string `json:"watchlist"`
	Datasource struct {
		Source         string `json:"source"`
		Exchange       string `json:"exchange"`
		InstrumentType string `json:"instrument_type"`
		DisplayName    string `json:"display_name"`
	} `json:"datasource"`
	Modes struct {
		Live      bool `json:"live"`
		Confirmed bool `json:"confirmed"`
	} `json:"modes"`
	Symbols       []symEntry `json:"symbols"`
	Opportunities []any      `json:"opportunities"`
}

// fetchAll fetches every native timeframe for one symbol in parallel.
// Synthesis sources (15m/1h) fetch deep; others fetch the full window.
func fetchAll(datasource, symbol string) (map[string][]bar, map[string]error) {
	results := map[string][]bar{}
	errs := map[string]error{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 12)
	for _, tf := range timeframes {
		if tf.src != "" {
			continue
		}
		wg.Add(1)
		go func(tf timeframe) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			limit := fetchWindow
			if tf.name == "15m" || tf.name == "1h" {
				limit = synthFetch
			}
			bars, err := fetchBars(datasource, symbol, tf, limit)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs[tf.name] = err
			} else {
				results[tf.name] = bars
			}
		}(tf)
	}
	wg.Wait()
	return results, errs
}

func scanSymbol(dir, symbol, generatedAt string, cfg appConfig) (symEntry, string) {
	datasource := cfg.Datasource
	entry := symEntry{
		Symbol: symbol, InstID: symbol + "USDT",
		Exchange: "Binance", InstrumentType: "永续合约",
		PriceTime: generatedAt,
	}
	if datasource == "okx-swap" {
		entry.InstID = symbol + "-USDT-SWAP"
		entry.Exchange = "OKX"
	}
	native, errs := fetchAll(datasource, symbol)

	// UTC-week cache for the 1w oscillator row (OKX only; Binance
	// native 1w bars are already UTC-aligned). Refreshed from the
	// native 1h bars just fetched; backfills while incomplete.
	var weeklyWeeks []bar
	weeklyComplete := false
	if datasource == "okx-swap" {
		if h1, ok := native["1h"]; ok {
			if weeklyAsync {
				// Serve mode: never block the snapshot on backfill;
				// refresh in the background after the cycle.
				weeklyWeeks, weeklyComplete = loadWeeklyCache(dir, symbol)
				stashFresh1h(symbol, h1)
			} else {
				weeklyWeeks, weeklyComplete = refreshWeeklyCache(dir, symbol, h1)
			}
		}
	}

	lastErr := ""
	for _, tf := range timeframes {
		te := tfEntry{TF: tf.name, Status: "error", UpdatedAt: generatedAt}
		var bars []bar    // Fib / radius-keltner window
		var oscBars []bar // full fetched history for the osc row
		if tf.src != "" {
			src, ok := native[tf.src]
			if !ok {
				te.Reason = fmt.Sprintf("%v", errs[tf.src])
				lastErr = fmt.Sprintf("%s %s: %s", symbol, tf.name, te.Reason)
				entry.Timeframes = append(entry.Timeframes, te)
				continue
			}
			bars = aggregateBars(src, tf.periodMs)
			oscBars = bars
		} else if err, bad := errs[tf.name]; bad {
			te.Reason = err.Error()
			lastErr = fmt.Sprintf("%s %s: %s", symbol, tf.name, te.Reason)
			entry.Timeframes = append(entry.Timeframes, te)
			continue
		} else {
			oscBars = native[tf.name]
			if len(oscBars) > oscWindow {
				oscBars = oscBars[len(oscBars)-oscWindow:]
			}
			bars = native[tf.name]
			if tf.name == "15m" || tf.name == "1h" {
				if len(bars) > synthWindow {
					bars = bars[len(bars)-synthWindow:]
				}
			}
		}
		if tf.name == "1w" && datasource == "okx-swap" {
			// Only a complete cache may feed the 1w row; truncated
			// history flips values (Python scanner rule).
			if weeklyComplete && len(weeklyWeeks) > 0 {
				oscBars = weeklyWeeks
			} else {
				oscBars = nil
			}
		}
		// 白线·月湾 snapshot for every timeframe, framework or not,
		// on the same bars the Fib sees (Python scanner parity).
		te.RadiusKeltner = computeRadiusKeltner(bars)

		fibBars := bars
		if len(fibBars) > fibWindow {
			fibBars = fibBars[len(fibBars)-fibWindow:]
		}
		fib := computeFib(fibBars)
		te.Bars = len(bars)
		if len(bars) > 0 && (entry.Price == nil || tf.name == "5m") {
			p := bars[len(bars)-1].Close
			entry.Price = &p
			entry.PriceTime = time.UnixMilli(bars[len(bars)-1].TS).In(cst).Format("2006-01-02T15:04:05+08:00")
		}
		if fib.Status != "ok" {
			te.Status = "warming_up"
			te.Reason = fib.Reason
			entry.Timeframes = append(entry.Timeframes, te)
			continue
		}
		te.Status = "ok"
		te.Top, te.Bottom = &fib.Top, &fib.Bottom
		te.StartPrice, te.EndPrice = &fib.Start, &fib.End
		te.Levels = fib.Levels
		te.Touched = detectTouches(fib)
		te.SwingID = fib.SwingID
		if tf.name == "5m" {
			p := fib.Price
			entry.Price = &p
			entry.PriceTime = fib.PriceTime
		}
		if cfg.Modes.Confirmed {
			te.LevelsConfirmed = fib.Levels
			te.TopConfirmed, te.BottomConfirmed = &fib.Top, &fib.Bottom
			// live mode not implemented in lite: fields stay null,
			// like the Python scanner writes for a paused mode.
			sw := swingState(bars, fib, generatedAt)
			if sw != nil {
				sw.Symbol, sw.TF, sw.SwingID = symbol, tf.name, fib.SwingID
				// 震荡波 | RSI 均线 | 资金流 status row, framework
				// cards only, full fetched history (osc.go).
				if oscBars != nil {
					sw.OscStatus = computeOscStatus(oscBars)
				}
			}
			te.Swing = sw
			te.SwingConfirmed = sw
			// Blue/orange dots on the 白线·月湾 chart at the
			// framework start / farthest bar, corresponding to
			// the path chart's blue/orange dots.
			if sw != nil {
				annotateFwDots(te.RadiusKeltner, bars, sw.fwStartTS, sw.fwFarTS)
			}
		}
		entry.Timeframes = append(entry.Timeframes, te)
	}
	allErr, anyErr := true, false
	for _, te := range entry.Timeframes {
		if te.Status != "error" {
			allErr = false
		} else {
			anyErr = true
		}
	}
	switch {
	case allErr:
		entry.Status = "invalid"
	case anyErr:
		entry.Status = "partial"
	}
	if cfg.Modes.Confirmed {
		entry.Judgment = computeJudgment(entry.Timeframes)
		entry.JudgmentConfirmed = entry.Judgment
	}
	return entry, lastErr
}

func runCycle(dir string) error {
	started := time.Now()
	cfg := getConfig()
	gen := time.Now().In(cst)
	generatedAt := gen.Format("2006-01-02T15:04:05-07:00")

	// Symbols in parallel too; each symbol fans out its own fetches.
	entries := make([]symEntry, len(cfg.Symbols))
	errs := make([]string, len(cfg.Symbols))
	var wg sync.WaitGroup
	for i, sym := range cfg.Symbols {
		wg.Add(1)
		go func(i int, sym string) {
			defer wg.Done()
			entries[i], errs[i] = scanSymbol(dir, sym, generatedAt, cfg)
		}(i, sym)
	}
	wg.Wait()

	var snap snapshot
	snap.GeneratedAt = generatedAt
	snap.GeneratedAtTS = gen.UnixMilli()
	snap.Scanner.LastCheck = generatedAt
	snap.Scanner.NextCheck = gen.Add(pollSecs * time.Second).
		Format("2006-01-02T15:04:05-07:00")
	snap.Scanner.PollIntervalSecs = pollSecs
	snap.Scanner.Status = "ok"
	for _, e := range errs {
		if e != "" {
			snap.Scanner.Status = "partial"
			errCopy := e
			snap.Scanner.LastError = &errCopy
		}
	}
	snap.Watchlist = cfg.Symbols
	snap.Datasource.Source = cfg.Datasource
	snap.Datasource.Exchange = "Binance"
	snap.Datasource.InstrumentType = "永续合约"
	snap.Datasource.DisplayName = "Binance 永续合约"
	if cfg.Datasource == "okx-swap" {
		snap.Datasource.Exchange = "OKX"
		snap.Datasource.DisplayName = "OKX 永续合约"
	}
	snap.Modes.Live = false
	snap.Modes.Confirmed = cfg.Modes.Confirmed
	snap.Symbols = entries
	snap.Opportunities = []any{}

	data, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "dashboard_snapshot.json.tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(dir, "dashboard_snapshot.json")); err != nil {
		return err
	}
	publishSnapshot(data, generatedAt)
	if weeklyAsync && cfg.Datasource == "okx-swap" {
		go refreshWeeklyBackground(dir)
	}
	fw, oscRows, rkSnaps := 0, 0, 0
	for _, e := range entries {
		for _, te := range e.Timeframes {
			if te.Swing != nil {
				fw++
				if te.Swing.OscStatus != nil {
					oscRows++
				}
			}
			if te.RadiusKeltner != nil {
				rkSnaps++
			}
		}
	}
	errStr := "None"
	if snap.Scanner.LastError != nil {
		errStr = *snap.Scanner.LastError
	}
	fmt.Printf("%s cycle done in %.1fs: %d symbol(s), %d framework(s), "+
		"osc_status %d row(s), radius_keltner %d snapshot(s), error=%s\n",
		generatedAt, time.Since(started).Seconds(), len(entries), fw,
		oscRows, rkSnaps, errStr)
	return nil
}

func main() {
	once := flag.Bool("once", false, "one cycle then exit")
	loop := flag.Bool("loop", false, "repeat every 300s (no website)")
	serve := flag.Bool("serve", false,
		"built-in dashboard website + scanner loop")
	port := flag.Int("port", 8080, "dashboard port (-serve)")
	addr := flag.String("addr", "0.0.0.0",
		"dashboard bind address (-serve); use 127.0.0.1 behind a tunnel")
	dir := flag.String("dir", ".",
		"directory for dashboard_snapshot.json / config.json / weekly cache")
	ds := flag.String("datasource", os.Getenv("DATASOURCE"),
		"binance-swap (default) or okx-swap; env DATASOURCE also works; "+
			"overrides config.json")
	flag.Parse()
	// Railway (and similar PaaS) inject the listen port via $PORT;
	// an explicit -port flag still wins.
	if *port == 8080 {
		if p := os.Getenv("PORT"); p != "" {
			if n, err := strconv.Atoi(p); err == nil && n > 0 {
				*port = n
			}
		}
	}
	if err := os.MkdirAll(*dir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	loadConfig(*dir)
	if *ds != "" {
		if *ds != "binance-swap" && *ds != "okx-swap" {
			fmt.Fprintln(os.Stderr, "unknown datasource:", *ds,
				"(want binance-swap or okx-swap)")
			os.Exit(2)
		}
		cfgMu.Lock()
		cfg.Datasource = *ds
		cfgMu.Unlock()
	}
	if *serve {
		if err := serveDashboard(*dir, *addr, *port); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	for {
		if err := runCycle(*dir); err != nil {
			fmt.Fprintln(os.Stderr, "ERROR cycle aborted:", err)
			if !*loop {
				os.Exit(1)
			}
		}
		if *once || !*loop {
			return
		}
		time.Sleep(pollSecs * time.Second)
	}
}
