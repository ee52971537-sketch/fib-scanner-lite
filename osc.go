package main

// Oscillator Matrix + RSI Primed status row: faithful port of osc.py
// (Lux Algo Oscillator Matrix 6.0 + ChartPrime RSI Primed, Heikin Ashi),
// which was verified against Liu's OpenMarket chart 2026-12-03.
// Display rules (Liu 2026-12-03/04): 震荡波 value + 超买>+20/超卖<-20;
// RSI 均线 MA value judged vs 70/30; 资金流 state only, direction first
// (flow vs prev bar), big money only from the dark shade
// (flow > bullAvg && flow > 10 / flow < bearAvg && flow < -10), with
// the "大资金还在" note when direction and big money disagree.
// Divergence/reversal are NOT computed: Liu dropped both from the
// status row and they do not affect the latest values.

import "math"

var nan = math.NaN()

func isNaN(x float64) bool { return math.IsNaN(x) }

// round2 matches Python round(v, 2) (half-to-even).
func round2(v float64) float64 { return math.RoundToEven(v*100) / 100 }

func round2Ptr(v float64) *float64 {
	if isNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	r := round2(v)
	return &r
}

// ---------------------------------------------------------- Pine basics

func smaSeries(vals []float64, n int) []float64 {
	out := make([]float64, len(vals))
	for i := range vals {
		if i+1 < n {
			out[i] = nan
			continue
		}
		sum := 0.0
		bad := false
		for _, x := range vals[i-n+1 : i+1] {
			if isNaN(x) {
				bad = true
				break
			}
			sum += x
		}
		if bad {
			out[i] = nan
		} else {
			out[i] = sum / float64(n)
		}
	}
	return out
}

func emaSeries(vals []float64, n int) []float64 {
	alpha := 2.0 / (float64(n) + 1.0)
	out := make([]float64, len(vals))
	prev := nan
	for i, v := range vals {
		if isNaN(v) {
			out[i] = nan
			continue
		}
		if isNaN(prev) {
			prev = v
		} else {
			prev = alpha*v + (1.0-alpha)*prev
		}
		out[i] = prev
	}
	return out
}

func rmaSeries(vals []float64, n int) []float64 {
	alpha := 1.0 / float64(n)
	out := make([]float64, len(vals))
	prev := nan
	for i, v := range vals {
		if isNaN(v) {
			out[i] = nan
			continue
		}
		if isNaN(prev) {
			prev = v
		} else {
			prev = alpha*v + (1.0-alpha)*prev
		}
		out[i] = prev
	}
	return out
}

func highestSeries(vals []float64, n int) []float64 {
	out := make([]float64, len(vals))
	for i := range vals {
		if i+1 < n {
			out[i] = nan
			continue
		}
		m := nan
		for _, x := range vals[i-n+1 : i+1] {
			if isNaN(x) {
				m = nan
				break
			}
			m = math.Max(m, x)
			if isNaN(m) {
				m = x
			}
		}
		out[i] = m
	}
	return out
}

func lowestSeries(vals []float64, n int) []float64 {
	out := make([]float64, len(vals))
	for i := range vals {
		if i+1 < n {
			out[i] = nan
			continue
		}
		m := nan
		for _, x := range vals[i-n+1 : i+1] {
			if isNaN(x) {
				m = nan
				break
			}
			if isNaN(m) {
				m = x
			} else {
				m = math.Min(m, x)
			}
		}
		out[i] = m
	}
	return out
}

// linregSeries: Pine ta.linreg(source, n, 0), value at current bar.
func linregSeries(vals []float64, n int) []float64 {
	out := make([]float64, len(vals))
	sx, sxx := 0.0, 0.0
	for x := 0; x < n; x++ {
		sx += float64(x)
		sxx += float64(x * x)
	}
	denom := float64(n)*sxx - sx*sx
	for i := range vals {
		if i+1 < n {
			out[i] = nan
			continue
		}
		w := vals[i-n+1 : i+1]
		sy, sxy, bad := 0.0, 0.0, false
		for x, y := range w {
			if isNaN(y) {
				bad = true
				break
			}
			sy += y
			sxy += float64(x) * y
		}
		if bad {
			out[i] = nan
			continue
		}
		slope := (float64(n)*sxy - sx*sy) / denom
		intercept := (sy - slope*sx) / float64(n)
		out[i] = intercept + slope*float64(n-1)
	}
	return out
}

// mfiSeries: Pine ta.mfi on typical price (h+l+c)/3, flows tp*vol.
// osc.py calls it with half,half,half so tp == half.
func mfiSeries(highs, lows, closes, vols []float64, n int) []float64 {
	tps := make([]float64, len(closes))
	for i := range closes {
		tps[i] = (highs[i] + lows[i] + closes[i]) / 3.0
	}
	up := make([]float64, len(tps))
	dn := make([]float64, len(tps))
	for i := 1; i < len(tps); i++ {
		if tps[i] > tps[i-1] {
			up[i] = tps[i] * vols[i]
		} else if tps[i] < tps[i-1] {
			dn[i] = tps[i] * vols[i]
		}
	}
	out := make([]float64, len(tps))
	for i := range tps {
		if i+1 < n {
			out[i] = nan
			continue
		}
		pu, pd := 0.0, 0.0
		for k := i - n + 1; k <= i; k++ {
			pu += up[k]
			pd += dn[k]
		}
		if pd == 0.0 {
			out[i] = 100.0
		} else {
			out[i] = 100.0 - 100.0/(1.0+pu/pd)
		}
	}
	return out
}

// ---------------------------------------------------------- Cheby filter

func cosh(x float64) float64 { return (math.Exp(x) + math.Exp(-x)) / 2.0 }
func sinh(x float64) float64 { return (math.Exp(x) - math.Exp(-x)) / 2.0 }
func acosh(x float64) float64 {
	return math.Log(x + math.Sqrt(x*x-1.0))
}
func asinh(x float64) float64 {
	return math.Log(x + math.Sqrt(x*x+1.0))
}

type chebyState struct{ value float64 }

func newCheby() *chebyState { return &chebyState{value: nan} }

func (s *chebyState) update(src, length, ripple float64) float64 {
	a := cosh(acosh(1.0/(1.0-ripple)) / length)
	b := sinh(asinh(1.0/ripple) / length)
	g := (a - b) / (a + b)
	prev := 0.0
	if !isNaN(s.value) {
		prev = s.value
	}
	if isNaN(src) {
		s.value = nan
		return nan
	}
	s.value = (1.0-g)*src + g*prev
	return s.value
}

type rsiPipeline struct {
	srcF, upF, dnF *chebyState
	prevF          float64
}

func newRsiPipeline() *rsiPipeline {
	return &rsiPipeline{newCheby(), newCheby(), newCheby(), nan}
}

func (p *rsiPipeline) update(src float64) float64 {
	const length, smoothing = 24.0, 3.0
	filtered := p.srcF.update(src, smoothing, 0.5)
	delta := nan
	if !isNaN(filtered) && !isNaN(p.prevF) {
		delta = filtered - p.prevF
	}
	p.prevF = filtered
	up, dn := nan, nan
	if !isNaN(delta) {
		up = math.Max(delta, 0.0)
		dn = -math.Min(delta, 0.0)
	}
	upF := p.upF.update(up, length, 0.5)
	dnF := p.dnF.update(dn, length, 0.5)
	if isNaN(upF) || isNaN(dnF) {
		return nan
	}
	if dnF == 0.0 {
		return 100.0
	}
	return 100.0 - (100.0 / (1.0 + upF/dnF))
}

type cycleEstimator struct {
	index         int
	previous      float64
	previousDelta float64
	lastPeak      int
	lastTrough    int
	period        float64
}

func newCycleEstimator() *cycleEstimator {
	return &cycleEstimator{previous: nan, previousDelta: nan,
		lastPeak: -1, lastTrough: -1, period: 24.0}
}

func (e *cycleEstimator) update(src float64) int {
	if !isNaN(src) && !isNaN(e.previous) {
		delta := src - e.previous
		if !isNaN(e.previousDelta) {
			if e.previousDelta > 0.0 && delta <= 0.0 {
				pivot := e.index - 1
				if e.lastPeak >= 0 {
					e.period = math.Max(1.0,
						math.Min(2048.0, float64(pivot-e.lastPeak)))
				}
				e.lastPeak = pivot
			}
			if e.previousDelta < 0.0 && delta >= 0.0 {
				pivot := e.index - 1
				if e.lastTrough >= 0 {
					e.period = math.Max(1.0,
						math.Min(2048.0, float64(pivot-e.lastTrough)))
				}
				e.lastTrough = pivot
			}
		}
		e.previousDelta = delta
	}
	e.previous = src
	e.index++
	return int(math.RoundToEven(e.period)) // Python round()
}

// ---------------------------------------------------------- Oscillator

type oscLatest struct {
	sig, signal, flow, flowPrev, bullAvg, bearAvg float64
}

func meanSkipNaN(vals []float64) float64 {
	sum, cnt := 0.0, 0
	for _, x := range vals {
		if !isNaN(x) {
			sum += x
			cnt++
		}
	}
	if cnt == 0 {
		return nan
	}
	return sum / float64(cnt)
}

// computeOscillator: Lux Oscillator Matrix 6.0 core, latest bar only
// (bull/bear money-flow lists are stateful over the whole history).
func computeOscillator(bars []bar) oscLatest {
	n := len(bars)
	h := make([]float64, n)
	l := make([]float64, n)
	c := make([]float64, n)
	v := make([]float64, n)
	half := make([]float64, n)
	for i, b := range bars {
		h[i], l[i], c[i], v[i] = b.High, b.Low, b.Close, b.Vol
		half[i] = (b.High + b.Low) / 2.0
	}
	hi := highestSeries(h, 7)
	lo := lowestSeries(l, 7)
	av := smaSeries(half, 7)
	norm := make([]float64, n)
	for i := 0; i < n; i++ {
		if isNaN(hi[i]) || isNaN(lo[i]) || isNaN(av[i]) {
			norm[i] = nan
			continue
		}
		den := hi[i] - lo[i]
		if den == 0.0 {
			norm[i] = nan
		} else {
			norm[i] = (c[i] - (hi[i]+lo[i]+av[i])/3.0) / den * 100.0
		}
	}
	lr := linregSeries(norm, 7)
	sig := emaSeries(lr, 3)
	signal := smaSeries(sig, 2)
	mfi := mfiSeries(half, half, half, v, 35)
	mfiShifted := make([]float64, n)
	for i, x := range mfi {
		if isNaN(x) {
			mfiShifted[i] = nan
		} else {
			mfiShifted[i] = x - 50.0
		}
	}
	flow := smaSeries(mfiShifted, 6)

	// Money-flow bull/bear running lists (mean of last <=36 values).
	// Cap is moneyFlowLength+1 = 36: pop when size > 35 before insert.
	// NOTE: the bear-list insertion compares against the BULL mean —
	// Lux's original logic, not a typo (see osc.py 2026-12-04 note).
	bullVals := []float64{nan}
	bearVals := []float64{nan}
	var flowHist []float64
	var last oscLatest
	prevFlow := nan
	for i := 0; i < n; i++ {
		fv := flow[i]
		flowHist = append(flowHist, fv)
		if !isNaN(fv) {
			prior := nan
			if len(flowHist) > 35 {
				prior = flowHist[len(flowHist)-36]
			}
			if fv > 0.0 {
				if len(bearVals) > 1 {
					bearVals = bearVals[:len(bearVals)-1]
				}
				if len(bullVals) > 35 {
					bullVals = bullVals[:len(bullVals)-1]
				}
				bullMean := meanSkipNaN(bullVals)
				ins := fv
				if !(!isNaN(bullMean) && fv > bullMean) &&
					!isNaN(prior) && prior > 0.0 {
					ins = prior
				}
				bullVals = append([]float64{ins}, bullVals...)
			} else if fv < 0.0 {
				if len(bullVals) > 1 {
					bullVals = bullVals[:len(bullVals)-1]
				}
				if len(bearVals) > 35 {
					bearVals = bearVals[:len(bearVals)-1]
				}
				bullMean := meanSkipNaN(bullVals)
				ins := fv
				if !(!isNaN(bullMean) && fv < bullMean) &&
					!isNaN(prior) && prior < 0.0 {
					ins = prior
				}
				bearVals = append([]float64{ins}, bearVals...)
			}
		}
		last = oscLatest{
			sig: sig[i], signal: signal[i], flow: fv,
			flowPrev: prevFlow,
			bullAvg:  meanSkipNaN(bullVals),
			bearAvg:  meanSkipNaN(bearVals),
		}
		prevFlow = fv
	}
	return last
}

// ---------------------------------------------------------- RSI Primed

type rsiPrimedLatest struct {
	rsi, rsiMA float64
	maLen      int
}

// computeRsiPrimed: ChartPrime RSI Primed, Heikin Ashi style.
func computeRsiPrimed(bars []bar) rsiPrimedLatest {
	pOpen := newRsiPipeline()
	pHigh := newRsiPipeline()
	pLow := newRsiPipeline()
	pClose := newRsiPipeline()
	maFilter := newCheby()
	cyc := newCycleEstimator()
	seen := map[int]bool{}
	var order []int
	counts := map[int]int{}
	prevHaO, prevHaC := nan, nan
	var last rsiPrimedLatest
	for _, b := range bars {
		so := pOpen.update(b.Open)
		sh := pHigh.update(b.High)
		sl := pLow.update(b.Low)
		sc := pClose.update(b.Close)
		rawHc, rawHo, rawHh, rawHl := nan, nan, nan, nan
		if !(isNaN(so) || isNaN(sh) || isNaN(sl) || isNaN(sc)) {
			rawHc = (so + sh + sl + sc) / 4.0
			if isNaN(prevHaO) {
				rawHo = (so + sc) / 2.0
			} else {
				pc := 0.0
				if !isNaN(prevHaC) {
					pc = prevHaC
				}
				rawHo = (prevHaO + pc) / 2.0
			}
			rawHh = math.Max(sh, math.Max(rawHo, rawHc))
			rawHl = math.Min(sl, math.Min(rawHo, rawHc))
		}
		prevHaO, prevHaC = rawHo, rawHc
		ohlc4 := nan
		if !isNaN(rawHc) {
			ohlc4 = (rawHc + rawHo + rawHh + rawHl) / 4.0
		}
		cycNo := cyc.update(ohlc4)
		if cycNo < 1 {
			cycNo = 1
		}
		if cycNo > 2048 {
			cycNo = 2048
		}
		if !seen[cycNo] {
			seen[cycNo] = true
			order = append(order, cycNo)
			counts[cycNo] = 0
		}
		counts[cycNo]++
		maxCycle := order[0]
		maxCount := counts[maxCycle]
		for _, cand := range order[1:] {
			if counts[cand] > maxCount {
				maxCount = counts[cand]
				maxCycle = cand
			}
		}
		aema := maFilter.update(ohlc4, float64(maxCycle)*1.0, 0.05)
		last = rsiPrimedLatest{rsi: rawHc, rsiMA: aema, maLen: maxCycle}
	}
	return last
}

// ---------------------------------------------------------- UTC weeks

const (
	weekMs      = 7 * 24 * 60 * 60 * 1000
	mondayOffMs = 4 * 24 * 60 * 60 * 1000 // 1970-01-01 Thu + 4d = Mon
	oscWindow   = 1000
	oscMinBars  = 60
)

// aggregateUTCWeeks: ascending 1h bars -> UTC-week bars (Mon 00:00 UTC).
// Leading partial week dropped when <100 hourly bars and not the only
// group; trailing partial group is the forming week, kept. Port of
// osc.py aggregate_utc_weeks (OKX native 1W aligns to Beijing time,
// Liu's chart to UTC, hence this rebuild).
func aggregateUTCWeeks(hourly []bar) []bar {
	var order []int64
	groups := map[int64][]bar{}
	for _, b := range hourly {
		key := ((b.TS-mondayOffMs)/weekMs)*weekMs + mondayOffMs
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], b)
	}
	var out []bar
	for idx, key := range order {
		g := groups[key]
		if idx == 0 && len(g) < 100 && len(order) > 1 {
			continue
		}
		agg := bar{TS: key, Open: g[0].Open, High: g[0].High, Low: g[0].Low}
		for _, b := range g {
			agg.High = math.Max(agg.High, b.High)
			agg.Low = math.Min(agg.Low, b.Low)
			agg.Close = b.Close
			agg.Vol += b.Vol
		}
		out = append(out, agg)
	}
	return out
}

// ---------------------------------------------------------- display states

func stateSig(v float64) (string, string) {
	if isNaN(v) {
		return "—", "#80868b"
	}
	if v > 20 {
		return "超买（做空条件）", "#d93025"
	}
	if v < -20 {
		return "超卖（做多条件）", "#188038"
	}
	return "正常", "#80868b"
}

func stateRsiMA(v float64) (string, string) {
	if isNaN(v) {
		return "—", "#80868b"
	}
	if v > 70 {
		return "超买（做空条件）", "#d93025"
	}
	if v < 30 {
		return "超卖（做多条件）", "#188038"
	}
	return "正常", "#80868b"
}

func stateFlow(flow, prevFlow, bullAvg, bearAvg float64) (string, string, bool) {
	if isNaN(flow) || isNaN(prevFlow) {
		return "—", "#80868b", false
	}
	bullBig := !isNaN(bullAvg) && flow > bullAvg && flow > 10.0
	bearBig := !isNaN(bearAvg) && flow < bearAvg && flow < -10.0
	if flow > prevFlow {
		if bullBig {
			return "大资金入场", "#188038", true
		}
		if bearBig {
			return "资金流入（空头大资金还在）", "#188038", false
		}
		return "资金流入", "#188038", false
	}
	if flow < prevFlow {
		if bearBig {
			return "大资金离场", "#d93025", true
		}
		if bullBig {
			return "资金流出（多头大资金还在）", "#d93025", false
		}
		return "资金流出", "#d93025", false
	}
	return "资金持平", "#80868b", false
}

// oscStatus is the snapshot's osc_status object (field order and names
// identical to osc.py compute_osc_status).
type oscStatus struct {
	Sig       float64  `json:"sig"`
	SigState  string   `json:"sig_state"`
	SigColor  string   `json:"sig_color"`
	RsiMA     float64  `json:"rsi_ma"`
	RsiState  string   `json:"rsi_state"`
	RsiColor  string   `json:"rsi_color"`
	FlowState string   `json:"flow_state"`
	FlowColor string   `json:"flow_color"`
	FlowBadge bool     `json:"flow_badge"`
	MaLen     int      `json:"ma_len"`
	Bars      int      `json:"bars"`
	Flow      *float64 `json:"flow"`
	FlowPrev  *float64 `json:"flow_prev"`
	BullAvg   *float64 `json:"bull_avg"`
	BearAvg   *float64 `json:"bear_avg"`
}

// computeOscStatus returns nil when bars are too short (caller leaves
// osc_status absent), exactly like osc.py.
func computeOscStatus(bars []bar) *oscStatus {
	if len(bars) < oscMinBars {
		return nil
	}
	latest := computeOscillator(bars)
	rsi := computeRsiPrimed(bars)
	if isNaN(latest.sig) || isNaN(rsi.rsiMA) {
		return nil
	}
	sTxt, sCol := stateSig(latest.sig)
	mTxt, mCol := stateRsiMA(rsi.rsiMA)
	fTxt, fCol, fBadge := stateFlow(latest.flow, latest.flowPrev,
		latest.bullAvg, latest.bearAvg)
	return &oscStatus{
		Sig: round2(latest.sig), SigState: sTxt, SigColor: sCol,
		RsiMA: round2(rsi.rsiMA), RsiState: mTxt, RsiColor: mCol,
		FlowState: fTxt, FlowColor: fCol, FlowBadge: fBadge,
		MaLen: rsi.maLen, Bars: len(bars),
		Flow: round2Ptr(latest.flow), FlowPrev: round2Ptr(latest.flowPrev),
		BullAvg: round2Ptr(latest.bullAvg), BearAvg: round2Ptr(latest.bearAvg),
	}
}
