package main

// Numeric parity check against the Python implementation. The harness
// (see README) writes a JSON file with bars + Python-computed
// osc_status / radius_keltner, points BARS_JSON at it, and runs
// `go test -run TestPythonParity -v`. Skipped when BARS_JSON is unset.

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

type parityCase struct {
	Label string `json:"label"`
	Bars  []struct {
		TS    int64   `json:"ts"`
		Open  float64 `json:"open"`
		High  float64 `json:"high"`
		Low   float64 `json:"low"`
		Close float64 `json:"close"`
		Vol   float64 `json:"vol"`
	} `json:"bars"`
	Osc *oscStatus  `json:"osc"`
	RK  *rkSnapshot `json:"rk"`
}

func closeEnough(t *testing.T, label, field string, got, want *float64) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Errorf("%s %s: got %v want %v", label, field, got, want)
		return
	}
	if got != nil && math.Abs(*got-*want) > 0.011 {
		t.Errorf("%s %s: got %v want %v", label, field, *got, *want)
	}
}

func TestPythonParity(t *testing.T) {
	path := os.Getenv("BARS_JSON")
	if path == "" {
		t.Skip("BARS_JSON not set")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cases []parityCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		bars := make([]bar, len(c.Bars))
		for i, b := range c.Bars {
			bars[i] = bar{b.TS, b.Open, b.High, b.Low, b.Close, b.Vol}
		}
		gotOsc := computeOscStatus(bars)
		if (gotOsc == nil) != (c.Osc == nil) {
			t.Errorf("%s osc: got nil=%v want nil=%v",
				c.Label, gotOsc == nil, c.Osc == nil)
		} else if gotOsc != nil {
			g, w := gotOsc, c.Osc
			t.Logf("%s osc: sig %.2f (py %.2f) rsi_ma %.2f (py %.2f) "+
				"flow %v bull %v bear %v state %s/%s/%s ma_len %d",
				c.Label, g.Sig, w.Sig, g.RsiMA, w.RsiMA,
				ptrStr(g.Flow), ptrStr(g.BullAvg), ptrStr(g.BearAvg),
				g.SigState, g.RsiState, g.FlowState, g.MaLen)
			if math.Abs(g.Sig-w.Sig) > 0.011 ||
				math.Abs(g.RsiMA-w.RsiMA) > 0.011 ||
				g.SigState != w.SigState || g.RsiState != w.RsiState ||
				g.FlowState != w.FlowState || g.FlowBadge != w.FlowBadge ||
				g.MaLen != w.MaLen {
				t.Errorf("%s osc mismatch: got %+v want %+v", c.Label, g, w)
			}
			closeEnough(t, c.Label, "flow", g.Flow, w.Flow)
			closeEnough(t, c.Label, "flow_prev", g.FlowPrev, w.FlowPrev)
			closeEnough(t, c.Label, "bull_avg", g.BullAvg, w.BullAvg)
			closeEnough(t, c.Label, "bear_avg", g.BearAvg, w.BearAvg)
		}
		gotRK := computeRadiusKeltner(bars)
		if (gotRK == nil) != (c.RK == nil) {
			t.Errorf("%s rk: got nil=%v want nil=%v",
				c.Label, gotRK == nil, c.RK == nil)
			continue
		}
		if gotRK == nil {
			continue
		}
		if len(gotRK.Basis) != len(c.RK.Basis) {
			t.Errorf("%s rk len: got %d want %d",
				c.Label, len(gotRK.Basis), len(c.RK.Basis))
			continue
		}
		last := len(gotRK.Basis) - 1
		t.Logf("%s rk[%d]: basis %v (py %v) sband %v (py %v) "+
			"band1 %v (py %v) trend %v (py %v)",
			c.Label, len(gotRK.Basis),
			ptrStr(gotRK.Basis[last]), ptrStr(c.RK.Basis[last]),
			ptrStr(gotRK.Sband[last]), ptrStr(c.RK.Sband[last]),
			ptrStr(gotRK.Band1[last]), ptrStr(c.RK.Band1[last]),
			intPtrStr(gotRK.Trend[last]), intPtrStr(c.RK.Trend[last]))
		for i := range gotRK.Basis {
			closeEnough(t, c.Label, "basis", gotRK.Basis[i], c.RK.Basis[i])
			closeEnough(t, c.Label, "sband", gotRK.Sband[i], c.RK.Sband[i])
			closeEnough(t, c.Label, "band1", gotRK.Band1[i], c.RK.Band1[i])
			closeEnough(t, c.Label, "closes", gotRK.Closes[i], c.RK.Closes[i])
			gt, wt := gotRK.Trend[i], c.RK.Trend[i]
			if (gt == nil) != (wt == nil) || (gt != nil && *gt != *wt) {
				t.Errorf("%s rk trend[%d]: got %v want %v",
					c.Label, i, intPtrStr(gt), intPtrStr(wt))
			}
		}
	}
}

func ptrStr(p *float64) string {
	if p == nil {
		return "null"
	}
	b, _ := json.Marshal(*p)
	return string(b)
}

func intPtrStr(p *int) string {
	if p == nil {
		return "null"
	}
	b, _ := json.Marshal(*p)
	return string(b)
}
