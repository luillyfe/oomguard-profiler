// Command oomguard-profiler is Render service #2 in the SuperPlane kill-switch
// canvas. The canvas calls POST /profile with the target's pprof URL; the worker
// fetches a live heap profile, parses it in-process, and returns the top
// allocators by in-use space, both as structured JSON and as a pprof-style text
// digest that the LLM component can read directly.
//
// It parses the pprof protobuf with github.com/google/pprof/profile rather than
// shelling out to `go tool pprof`, so the runtime image stays small and static
// and there is no dependency on the Go toolchain being present at runtime.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/pprof/profile"
)

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

type config struct {
	port          string
	workerToken   string        // optional shared secret (X-Worker-Token)
	fetchTimeout  time.Duration // timeout for pulling the target profile
	defaultProfPt string        // default profile path if caller omits it
	defaultTopN   int
}

func loadConfig() config {
	return config{
		port:          env("PORT", "8080"),
		workerToken:   env("WORKER_TOKEN", ""),
		fetchTimeout:  time.Duration(envInt("FETCH_TIMEOUT_SECONDS", 15)) * time.Second,
		defaultProfPt: env("DEFAULT_PROFILE_PATH", "/debug/pprof/heap"),
		defaultTopN:   envInt("DEFAULT_TOP_N", 12),
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// ---------------------------------------------------------------------------
// Request / response shapes
// ---------------------------------------------------------------------------

type profileRequest struct {
	// Either supply the full URL...
	PprofURL string `json:"pprof_url"`
	// ...or a base target plus an optional profile path.
	Target  string `json:"target"`
	Profile string `json:"profile"`
	TopN    int    `json:"top_n"`
}

type allocEntry struct {
	Function string  `json:"function"`
	File     string  `json:"file"`
	Line     int64   `json:"line"`
	FlatMB   float64 `json:"flat_mb"`
	FlatPct  float64 `json:"flat_pct"`
	CumMB    float64 `json:"cum_mb"`
	CumPct   float64 `json:"cum_pct"`
}

type profileResponse struct {
	SampleType   string       `json:"sample_type"`
	TotalInuseMB float64      `json:"total_inuse_mb"`
	Top          []allocEntry `json:"top"`
	Digest       string       `json:"digest"` // pprof-style text for the LLM
	Source       string       `json:"source"`
	CapturedAt   string       `json:"captured_at"`
}

// ---------------------------------------------------------------------------
// Handler
// ---------------------------------------------------------------------------

type worker struct {
	cfg config
	log *log.Logger
}

func (wk *worker) handleProfile(w http.ResponseWriter, r *http.Request) {
	if !wk.authOK(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}

	var req profileRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
		return
	}

	target, err := wk.resolveURL(req)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	topN := req.TopN
	if topN <= 0 {
		topN = wk.cfg.defaultTopN
	}

	prof, err := wk.fetchProfile(r.Context(), target)
	if err != nil {
		wk.log.Printf("fetch/parse failed for %s: %v", target, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("could not obtain profile: %v", err)})
		return
	}

	resp, err := analyze(prof, topN)
	if err != nil {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": err.Error()})
		return
	}
	resp.Source = target
	resp.CapturedAt = time.Now().UTC().Format(time.RFC3339)

	wk.log.Printf("profiled %s: total=%.1fMB top=%s", target, resp.TotalInuseMB, topName(resp.Top))
	writeJSON(w, http.StatusOK, resp)
}

// resolveURL turns the request into a single, validated http(s) URL.
func (wk *worker) resolveURL(req profileRequest) (string, error) {
	raw := req.PprofURL
	if raw == "" {
		if req.Target == "" {
			return "", fmt.Errorf("provide pprof_url or target")
		}
		path := req.Profile
		if path == "" {
			path = wk.cfg.defaultProfPt
		}
		raw = strings.TrimRight(req.Target, "/") + "/" + strings.TrimLeft(path, "/")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("bad url: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	// gc=1 makes the runtime GC before snapshotting, so inuse_space reflects
	// genuinely live memory rather than not-yet-collected garbage.
	q := u.Query()
	if q.Get("gc") == "" {
		q.Set("gc", "1")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (wk *worker) fetchProfile(ctx context.Context, target string) (*profile.Profile, error) {
	ctx, cancel := context.WithTimeout(ctx, wk.cfg.fetchTimeout)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("target returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	// profile.Parse transparently handles the gzip-encoded protobuf pprof emits.
	return profile.Parse(resp.Body)
}

func (wk *worker) authOK(r *http.Request) bool {
	if wk.cfg.workerToken == "" {
		return true
	}
	return r.Header.Get("X-Worker-Token") == wk.cfg.workerToken
}

// ---------------------------------------------------------------------------
// Analysis: top allocators by inuse_space
// ---------------------------------------------------------------------------

type funcAgg struct {
	name string
	file string
	line int64
	flat int64 // bytes where this function is the leaf
	cum  int64 // bytes for any sample whose stack includes this function
}

func analyze(prof *profile.Profile, topN int) (profileResponse, error) {
	idx := sampleIndex(prof, "inuse_space")
	if idx < 0 {
		// Fall back to alloc_space for non-heap or unusual profiles.
		idx = sampleIndex(prof, "alloc_space")
	}
	if idx < 0 {
		return profileResponse{}, fmt.Errorf("no inuse_space/alloc_space sample type in profile")
	}
	sampleType := prof.SampleType[idx].Type

	aggs := map[string]*funcAgg{}
	var total int64

	get := func(ln profile.Line) *funcAgg {
		if ln.Function == nil {
			return nil
		}
		key := ln.Function.Name + "@" + ln.Function.Filename + ":" + strconv.FormatInt(ln.Line, 10)
		a := aggs[key]
		if a == nil {
			a = &funcAgg{name: ln.Function.Name, file: ln.Function.Filename, line: ln.Line}
			aggs[key] = a
		}
		return a
	}

	for _, s := range prof.Sample {
		if idx >= len(s.Value) {
			continue
		}
		v := s.Value[idx]
		if v == 0 {
			continue
		}
		total += v

		// Flat: attribute to the leaf frame (innermost line of the leaf location).
		if len(s.Location) > 0 && len(s.Location[0].Line) > 0 {
			if a := get(s.Location[0].Line[0]); a != nil {
				a.flat += v
			}
		}

		// Cum: each distinct function appearing anywhere in the stack, counted once.
		seen := map[string]bool{}
		for _, loc := range s.Location {
			for _, ln := range loc.Line {
				if ln.Function == nil {
					continue
				}
				key := ln.Function.Name + "@" + ln.Function.Filename + ":" + strconv.FormatInt(ln.Line, 10)
				if seen[key] {
					continue
				}
				seen[key] = true
				if a := get(ln); a != nil {
					a.cum += v
				}
			}
		}
	}

	if total == 0 {
		return profileResponse{SampleType: sampleType, Digest: "profile contains no in-use memory"}, nil
	}

	list := make([]*funcAgg, 0, len(aggs))
	for _, a := range aggs {
		list = append(list, a)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].flat != list[j].flat {
			return list[i].flat > list[j].flat
		}
		return list[i].cum > list[j].cum
	})
	if topN < len(list) {
		list = list[:topN]
	}

	resp := profileResponse{
		SampleType:   sampleType,
		TotalInuseMB: bytesToMB(total),
		Top:          make([]allocEntry, 0, len(list)),
	}
	for _, a := range list {
		resp.Top = append(resp.Top, allocEntry{
			Function: a.name,
			File:     a.file,
			Line:     a.line,
			FlatMB:   bytesToMB(a.flat),
			FlatPct:  pct(a.flat, total),
			CumMB:    bytesToMB(a.cum),
			CumPct:   pct(a.cum, total),
		})
	}
	resp.Digest = renderDigest(resp, total)
	return resp, nil
}

func sampleIndex(prof *profile.Profile, typ string) int {
	for i, st := range prof.SampleType {
		if st.Type == typ {
			return i
		}
	}
	return -1
}

// renderDigest produces a compact, pprof-`-top`-like table. This is the text we
// hand to the LLM — it already knows how to read this shape.
func renderDigest(r profileResponse, total int64) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Profile: %s   Total in-use: %s\n", r.SampleType, humanMB(r.TotalInuseMB))
	fmt.Fprintf(&b, "%-9s %-7s %-9s %-7s %s\n", "flat", "flat%", "cum", "cum%", "function")
	for _, e := range r.Top {
		loc := shortFile(e.File)
		if e.Line > 0 {
			loc = fmt.Sprintf("%s:%d", loc, e.Line)
		}
		fmt.Fprintf(&b, "%-9s %-6.1f%% %-9s %-6.1f%% %s  %s\n",
			humanMB(e.FlatMB), e.FlatPct, humanMB(e.CumMB), e.CumPct, e.Function, loc)
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// main
// ---------------------------------------------------------------------------

func main() {
	cfg := loadConfig()
	wk := &worker{cfg: cfg, log: log.New(os.Stdout, "", log.LstdFlags|log.Lmsgprefix)}

	mux := http.NewServeMux()
	mux.HandleFunc("/profile", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		wk.handleProfile(w, r)
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	srv := &http.Server{
		Addr:              ":" + cfg.port,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	wk.log.Printf("profiler listening on :%s", cfg.port)
	if err := srv.ListenAndServe(); err != nil {
		wk.log.Fatalf("server error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func bytesToMB(b int64) float64 { return float64(b) / (1 << 20) }

func pct(part, total int64) float64 {
	if total == 0 {
		return 0
	}
	return float64(part) / float64(total) * 100
}

func humanMB(mb float64) string { return strconv.FormatFloat(mb, 'f', 1, 64) + "MB" }

func shortFile(f string) string {
	if i := strings.LastIndexByte(f, '/'); i >= 0 {
		return f[i+1:]
	}
	return f
}

func topName(top []allocEntry) string {
	if len(top) == 0 {
		return "(none)"
	}
	return top[0].Function
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
