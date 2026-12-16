package main

// Built-in dashboard server (-serve): fib.html is embedded in the
// binary, the scanner loop runs in the same process, and the page's
// settings.php / refresh.php / wait_snapshot.php endpoints are served
// directly (no PHP, no cron checkers, no queue files — a settings
// change applies immediately and triggers a fresh cycle).
//
// Settings supported: setsource (binance-swap / okx-swap only — the
// lite scanner has no spot/stock adapters), addcoin / removecoin
// (validated against the live source), setmodes (confirmed pause;
// live mode is not implemented in lite, snapshot always reports
// live=false). Config persists to config.json in the data dir.
//
// WARNING: authentication is opt-in via DASHBOARD_USER /
// DASHBOARD_PASSWORD env (HTTP Basic Auth on every route). Without
// them there is NO authentication: bind 127.0.0.1 (-addr) behind a
// tunnel with access control (like the Solare setup), or accept that
// anyone who can reach the port can change settings. On a public
// domain (e.g. Railway) both env vars MUST be set.

import (
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

//go:embed fib.html
var fibHTML []byte

type appConfig struct {
	Datasource string   `json:"datasource"`
	Symbols    []string `json:"symbols"`
	Modes      struct {
		Live      bool `json:"live"`
		Confirmed bool `json:"confirmed"`
	} `json:"modes"`
}

func defaultConfig() appConfig {
	var cfg appConfig
	cfg.Datasource = "binance-swap"
	cfg.Symbols = append([]string{}, symbols...)
	cfg.Modes.Live = false
	cfg.Modes.Confirmed = true
	return cfg
}

var (
	cfgMu  sync.Mutex
	cfg    = defaultConfig()
	cfgDir = "."
)

func getConfig() appConfig {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	out := cfg
	out.Symbols = append([]string{}, cfg.Symbols...)
	return out
}

func loadConfig(dir string) {
	cfgDir = dir
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil {
		return
	}
	var loaded appConfig
	if json.Unmarshal(data, &loaded) != nil {
		return
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if loaded.Datasource == "binance-swap" || loaded.Datasource == "okx-swap" {
		cfg.Datasource = loaded.Datasource
	}
	if len(loaded.Symbols) > 0 {
		valid := []string{}
		seen := map[string]bool{}
		for _, sym := range loaded.Symbols {
			sym = strings.ToUpper(strings.TrimSpace(sym))
			if coinRe.MatchString(sym) && !seen[sym] {
				seen[sym] = true
				valid = append(valid, sym)
			}
		}
		if len(valid) > 0 {
			cfg.Symbols = valid
		}
	}
	var raw map[string]json.RawMessage
	if json.Unmarshal(data, &raw) == nil {
		if _, ok := raw["modes"]; ok {
			cfg.Modes.Confirmed = loaded.Modes.Confirmed
		}
	}
	cfg.Modes.Live = false // live mode not implemented in lite
}

func saveConfigLocked() {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return
	}
	tmp := filepath.Join(cfgDir, "config.json.tmp")
	if os.WriteFile(tmp, data, 0o644) == nil {
		os.Rename(tmp, filepath.Join(cfgDir, "config.json"))
	}
}

// Weekly-cache backfill runs in the background in serve mode so the
// first snapshot is not delayed by it; -once/-loop refresh inline.
var (
	weeklyAsync  bool
	fresh1hMu    sync.Mutex
	fresh1hBySym = map[string][]bar{}
	weeklyBgMu   sync.Mutex
	weeklyBgBusy bool
)

func stashFresh1h(symbol string, bars []bar) {
	fresh1hMu.Lock()
	fresh1hBySym[symbol] = bars
	fresh1hMu.Unlock()
}

func refreshWeeklyBackground(dir string) {
	weeklyBgMu.Lock()
	if weeklyBgBusy {
		weeklyBgMu.Unlock()
		return
	}
	weeklyBgBusy = true
	weeklyBgMu.Unlock()
	defer func() {
		weeklyBgMu.Lock()
		weeklyBgBusy = false
		weeklyBgMu.Unlock()
	}()
	fresh1hMu.Lock()
	stash := fresh1hBySym
	fresh1hBySym = map[string][]bar{}
	fresh1hMu.Unlock()
	var wg sync.WaitGroup
	for sym, h1 := range stash {
		wg.Add(1)
		go func(sym string, h1 []bar) {
			defer wg.Done()
			refreshWeeklyCache(dir, sym, h1)
		}(sym, h1)
	}
	wg.Wait()
}

// ---------------------------------------------------------- scan loop

var (
	scanMu      sync.Mutex
	scanRunning bool
	scanQueued  bool
	snapMu      sync.Mutex
	lastSnap    []byte
	lastSnapGen string
	snapChanged = make(chan struct{}) // closed & replaced on new snapshot
)

// triggerScan runs a cycle now (async); if one is already running,
// queue exactly one more so settings changes are never lost.
func triggerScan(dir string) {
	scanMu.Lock()
	if scanRunning {
		scanQueued = true
		scanMu.Unlock()
		return
	}
	scanRunning = true
	scanMu.Unlock()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fmt.Fprintln(os.Stderr, "ERROR scan panic recovered:", r)
				scanMu.Lock()
				scanRunning = false
				scanQueued = false
				scanMu.Unlock()
			}
		}()
		for {
			if err := runCycle(dir); err != nil {
				fmt.Fprintln(os.Stderr, "ERROR cycle aborted:", err)
			}
			scanMu.Lock()
			if scanQueued {
				scanQueued = false
				scanMu.Unlock()
				continue
			}
			scanRunning = false
			scanMu.Unlock()
			return
		}
	}()
}

func publishSnapshot(data []byte, generatedAt string) {
	snapMu.Lock()
	lastSnap = data
	lastSnapGen = generatedAt
	close(snapChanged)
	snapChanged = make(chan struct{})
	snapMu.Unlock()
}

func currentSnapshot(dir string) ([]byte, string) {
	snapMu.Lock()
	data, gen := lastSnap, lastSnapGen
	snapMu.Unlock()
	if data != nil {
		return data, gen
	}
	// Fall back to the file (e.g. first cycle still running).
	raw, err := os.ReadFile(filepath.Join(dir, "dashboard_snapshot.json"))
	if err != nil {
		return nil, ""
	}
	var head struct {
		GeneratedAt string `json:"generated_at"`
	}
	json.Unmarshal(raw, &head)
	return raw, head.GeneratedAt
}

// ---------------------------------------------------------- HTTP

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	json.NewEncoder(w).Encode(v)
}

var coinRe = regexp.MustCompile(`^[A-Z0-9.]{2,12}$`)

func settingsHandler(dir string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		action := q.Get("action")
		fail := func(msg string) {
			writeJSON(w, map[string]string{"status": "failed", "error": msg})
		}
		switch action {
		case "setsource":
			source := q.Get("source")
			if source != "binance-swap" && source != "okx-swap" {
				fail("精简版只支持 Binance/OKX 永续数据源")
				return
			}
			cfgMu.Lock()
			cfg.Datasource = source
			saveConfigLocked()
			cfgMu.Unlock()
		case "addcoin", "removecoin":
			coin := strings.ToUpper(strings.TrimSpace(q.Get("coin")))
			if !coinRe.MatchString(coin) {
				fail("bad coin")
				return
			}
			if action == "addcoin" {
				cur := getConfig()
				for _, s := range cur.Symbols {
					if s == coin {
						fail(coin + " 已在列表里")
						return
					}
				}
				// Validate against the live source; never guess.
				tf5m := timeframes[0]
				bars, err := fetchBars(cur.Datasource, coin, tf5m, 2)
				if err != nil || len(bars) == 0 {
					fail("当前数据源上没有 " + coin)
					return
				}
				cfgMu.Lock()
				cfg.Symbols = append(cfg.Symbols, coin)
				saveConfigLocked()
				cfgMu.Unlock()
			} else {
				cfgMu.Lock()
				if len(cfg.Symbols) <= 1 {
					cfgMu.Unlock()
					fail("至少保留一个币种")
					return
				}
				kept := cfg.Symbols[:0]
				for _, s := range cfg.Symbols {
					if s != coin {
						kept = append(kept, s)
					}
				}
				cfg.Symbols = kept
				saveConfigLocked()
				cfgMu.Unlock()
			}
		case "setmodes":
			live, conf := q.Get("live"), q.Get("confirmed")
			if (live != "0" && live != "1") || (conf != "0" && conf != "1") {
				fail("bad modes")
				return
			}
			cfgMu.Lock()
			cfg.Modes.Confirmed = conf == "1"
			cfg.Modes.Live = false // not implemented in lite
			saveConfigLocked()
			cfgMu.Unlock()
		default:
			fail("bad action")
			return
		}
		writeJSON(w, map[string]string{"status": "queued"})
		triggerScan(dir)
	}
}

func serveDashboard(dir, addr string, port int) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/fib.html", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})
	mux.HandleFunc("/fib.html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Write(fibHTML)
	})
	mux.HandleFunc("/dashboard_snapshot.json",
		func(w http.ResponseWriter, r *http.Request) {
			data, _ := currentSnapshot(dir)
			if data == nil {
				http.Error(w, "no snapshot yet", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
			w.Write(data)
		})
	mux.HandleFunc("/settings.php", settingsHandler(dir))
	mux.HandleFunc("/refresh.php", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"status": "triggered", "method": "builtin"})
		triggerScan(dir)
	})
	mux.HandleFunc("/wait_snapshot.php",
		func(w http.ResponseWriter, r *http.Request) {
			since := r.URL.Query().Get("since")
			deadline := time.Now().Add(80 * time.Second)
			for {
				data, gen := currentSnapshot(dir)
				if data != nil && gen != "" && gen != since {
					w.Header().Set("Content-Type", "application/json")
					w.Header().Set("Cache-Control",
						"no-store, no-cache, must-revalidate")
					w.Write(data)
					return
				}
				if time.Now().After(deadline) {
					writeJSON(w, map[string]any{
						"changed": false, "generated_at": gen})
					return
				}
				snapMu.Lock()
				ch := snapChanged
				snapMu.Unlock()
				select {
				case <-ch:
				case <-time.After(2 * time.Second):
				case <-r.Context().Done():
					return
				}
			}
		})

	weeklyAsync = true
	// Scanner loop: immediate first cycle, then every pollSecs.
	triggerScan(dir)
	go func() {
		ticker := time.NewTicker(pollSecs * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			triggerScan(dir)
		}
	}()

	listen := fmt.Sprintf("%s:%d", addr, port)
	fmt.Printf("dashboard serving on http://%s/fib.html (datasource=%s)\n",
		listen, getConfig().Datasource)
	handler := basicAuth(mux)
	// Cloudflare Tunnel sidecar (entrypoint.sh runs cloudflared when
	// TUNNEL_TOKEN is set): the tunnel's public hostname
	// fib.hegel.xyz.ci points at localhost:25892, so also listen
	// there when the PaaS port differs.
	if os.Getenv("TUNNEL_TOKEN") != "" && port != 25892 {
		go func() {
			extra := &http.Server{Addr: "127.0.0.1:25892", Handler: handler}
			fmt.Println("dashboard also serving on http://127.0.0.1:25892 (tunnel)")
			if err := extra.ListenAndServe(); err != nil {
				fmt.Fprintln(os.Stderr, "tunnel listener:", err)
			}
		}()
	}
	srv := &http.Server{Addr: listen, Handler: handler}
	return srv.ListenAndServe()
}

// basicAuth wraps the mux with HTTP Basic Auth when both
// DASHBOARD_USER and DASHBOARD_PASSWORD are set; otherwise it is a
// pass-through (Solare localhost+tunnel setup). Protects fib.html,
// snapshot, settings.php and refresh.php alike.
func basicAuth(next http.Handler) http.Handler {
	user := os.Getenv("DASHBOARD_USER")
	pass := os.Getenv("DASHBOARD_PASSWORD")
	if user == "" || pass == "" {
		fmt.Fprintln(os.Stderr,
			"WARNING: DASHBOARD_USER/PASSWORD unset, dashboard unauthenticated")
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// CSRF guard: state-changing GET endpoints require a custom
		// header (fib.html sends it; cross-site <img> cannot).
		if (r.URL.Path == "/settings.php" || r.URL.Path == "/refresh.php") &&
			r.Header.Get("X-Fib-Action") != "1" {
			http.Error(w, "missing X-Fib-Action", http.StatusForbidden)
			return
		}
		if validAccessJWT(r) {
			next.ServeHTTP(w, r)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok ||
			subtle.ConstantTimeCompare([]byte(u), []byte(user)) != 1 ||
			subtle.ConstantTimeCompare([]byte(p), []byte(pass)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="fib"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
