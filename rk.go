package main

// 白线·月湾 snapshot: faithful port of radius_keltner.py (Radius Trend
// v5 + Polynomial Regression Keltner Channel, Liu approved 2026-12-04).
// 白线 = Keltner basis: polynomial regression length 100 on hlc3
// (least-squares fit, x=0 most recent, returns slope+intercept).
// 月湾 = Radius band fill between sband and band1; the dashboard
// computes the 4 gradient layers client-side from sband/band1.
// Output: last 120 bars of basis/sband/band1/closes/trend rounded to
// 2 decimals (null where unavailable), or nil under 102 bars.

import "math"

const (
	rkRegressionLen = 100
	rkStep          = 0.15
	rkMulti         = 2.0
	rkSnapshotBars  = 120
	rkMinBars       = 102
)

type rkSnapshot struct {
	Basis  []*float64 `json:"basis"`
	Sband  []*float64 `json:"sband"`
	Band1  []*float64 `json:"band1"`
	Closes []*float64 `json:"closes"`
	Trend  []*int     `json:"trend"`
	// Framework-start blue dot (Liu 2026-12-05, Python parity):
	// index of the framework-start bar inside this snapshot window,
	// plus blue->red age. Null when no framework, or when the start
	// bar is older than the window (dot not drawn; age still shown).
	FwStartIdx *int     `json:"fw_start_idx"`
	// Farthest-point orange dot: index of the path chart's orange
	// bar (extreme close since framework start) in this window.
	// Null when no orange dot or that bar is older than the window.
	FwFarIdx *int `json:"fw_far_idx"`
	FwAgeH     *float64 `json:"fw_age_h"`
	FwAgeMin   *int     `json:"fw_age_min"`
}

// annotateFwDots fills the blue/orange dot fields from the
// framework-start timestamp (first tolerance touch of the deepest
// level = path[0]) and the farthest-point timestamp (path chart's
// orange bar; 0 = no orange dot). bars must be the same series
// computeRadiusKeltner saw. Dots outside the window stay null.
func annotateFwDots(rk *rkSnapshot, bars []bar, fwTS, farTS int64) {
	if rk == nil || len(bars) == 0 || fwTS <= 0 {
		return
	}
	n := len(bars)
	// Same window start as computeRadiusKeltner (incl. n<120 wrap).
	sel := n - rkSnapshotBars
	if sel < 0 {
		sel += n
	}
	if sel < 0 {
		sel = 0
	}
	idxOf := func(ts int64) *int {
		if ts <= 0 || ts < bars[sel].TS {
			return nil
		}
		for i := sel; i < n; i++ {
			if bars[i].TS >= ts {
				idx := i - sel
				return &idx
			}
		}
		return nil
	}
	rk.FwStartIdx = idxOf(fwTS)
	rk.FwFarIdx = idxOf(farTS)
	ageH := math.Round(float64(bars[n-1].TS-fwTS)/3600000.0*10) / 10
	ageMin := int(math.Round(float64(bars[n-1].TS-fwTS) / 60000.0))
	rk.FwAgeH = &ageH
	rk.FwAgeMin = &ageMin
}

func polyRegressionAt(hlc3 []float64, i int) float64 {
	n := rkRegressionLen
	if i+1 < n {
		return nan
	}
	sx, sy, sxy, sx2 := 0.0, 0.0, 0.0, 0.0
	for j := 0; j < n; j++ {
		x := float64(j)
		y := hlc3[i-j]
		sx += x
		sy += y
		sxy += x * y
		sx2 += x * x
	}
	nf := float64(n)
	den := nf*sx2 - sx*sx
	if den == 0.0 {
		return nan
	}
	slope := (nf*sxy - sx*sy) / den
	intercept := (sy - slope*sx) / nf
	return slope + intercept
}

// sma3 queue with running sum, exact like the Python deques.
type sma3 struct {
	q   []float64
	sum float64
}

func (s *sma3) push(v float64) float64 {
	s.q = append(s.q, v)
	s.sum += v
	if len(s.q) > 3 {
		s.sum -= s.q[0]
		s.q = s.q[1:]
	}
	if len(s.q) == 3 {
		return s.sum / 3.0
	}
	return nan
}

func computeRadiusKeltner(bars []bar) *rkSnapshot {
	n := len(bars)
	if n < rkMinBars {
		return nil
	}
	hlc3 := make([]float64, n)
	for i, b := range bars {
		hlc3[i] = (b.High + b.Low + b.Close) / 3.0
	}
	basis := make([]float64, n)
	for i := range basis {
		basis[i] = nan
	}
	start := n - rkSnapshotBars
	if start < 0 {
		start = 0
	}
	for i := start; i < n; i++ {
		basis[i] = polyRegressionAt(hlc3, i)
	}

	// Radius Trend state machine (single pass, running sums).
	var rngQ []float64
	rngSum := 0.0
	var bandQ, upQ, loQ sma3
	band := 0.0
	trend := nan
	prevTrend := nan
	multi1, multi2 := 0.0, 0.0
	chPrev := nan
	chPrevSet := false // Python _change: NaN on first call (prev None)

	sband := make([]float64, n)
	band1 := make([]float64, n)
	trendArr := make([]float64, n)

	for i := 0; i < n; i++ {
		b := bars[i]
		h, l, c := b.High, b.Low, b.Close
		rng := math.Abs(h - l)
		if len(rngQ) == 100 {
			rngSum -= rngQ[0]
			rngQ = rngQ[1:]
		}
		rngQ = append(rngQ, rng)
		rngSum += rng
		d := rngSum / float64(len(rngQ))
		distance := d * rkMulti
		distance1 := d * 0.2

		if i == 101 {
			trend = 1.0
			band = l * 0.8
		}
		if !isNaN(band) {
			if c < band {
				trend = 0.0
			}
			if c > band {
				trend = 1.0
			}
		}
		ch := nan
		if chPrevSet {
			if trend != chPrev {
				ch = 1.0
			} else {
				ch = 0.0
			}
		}
		chPrev, chPrevSet = trend, true
		if prevTrend == 0.0 && !isNaN(ch) && ch != 0.0 {
			band = l - distance
		}
		if prevTrend == 1.0 && !isNaN(ch) && ch != 0.0 {
			band = h + distance
		}
		if i%3 == 0 && trend == 1.0 {
			multi1 = 0.0
			multi2 += rkStep
			band += distance1 * multi2
		}
		if i%3 == 0 && trend == 0.0 {
			multi1 += rkStep
			multi2 = 0.0
			band -= distance1 * multi1
		}

		sb := bandQ.push(band)
		up := upQ.push(band + distance*0.5)
		lo := loQ.push(band - distance*0.5)

		sband[i] = sb
		if trend == 1.0 {
			band1[i] = up
		} else {
			band1[i] = lo
		}
		trendArr[i] = trend
		prevTrend = trend
	}

	// Python slice(n-window, n) semantics, including the wrap when
	// n < window (e.g. 111 monthly bars -> last 9 entries).
	sel := n - rkSnapshotBars
	if sel < 0 {
		sel += n
	}
	if sel < 0 {
		sel = 0
	}
	out := &rkSnapshot{}
	for i := sel; i < n; i++ {
		out.Basis = append(out.Basis, round2Ptr(basis[i]))
		out.Sband = append(out.Sband, round2Ptr(sband[i]))
		out.Band1 = append(out.Band1, round2Ptr(band1[i]))
		out.Closes = append(out.Closes, round2Ptr(bars[i].Close))
		if isNaN(trendArr[i]) {
			out.Trend = append(out.Trend, nil)
		} else {
			t := 0
			if trendArr[i] == 1.0 {
				t = 1
			}
			out.Trend = append(out.Trend, &t)
		}
	}
	return out
}
