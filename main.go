// ccodepro-proxy — reverse proxy in front of api.ccode.si for 9router.
//
// Why: api.ccode.si serves the free models (deepseek-v4.1-flash-free,
// glm-*-free, ...) only to clients whose User-Agent is a Bun one — the CCode
// CLI sends "Bun/<version>". Anything else gets
//
//	400 permission_error plan_required "Free usage works in the CCode app only."
//
// 9router sends its own User-Agent and cannot be told to send another, so we
// rewrite it here. Upstream GET /v1/models is empty, so it is answered locally.
//
// Endpoints: everything is proxied except
//
//	GET  /            dashboard (basic auth when DASH_PASS is set)
//	GET  /stats       dashboard data as JSON
//	GET  /v1/models   static model list
//
// Env: LISTEN (:8902), UPSTREAM (https://api.ccode.si), DASH_PASS (off).
package main

import (
	"bytes"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"flag"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"sync"
	"time"
)

//go:embed dashboard.html
var dashboardHTML []byte

const uaRewrite = "Bun/1.4.2" // what the CCode CLI sends

var models = []string{
	"deepseek-v4.1-flash-free", "glm-5.3-free", "glm-5.4-free",
	"glm-5.3-flash-free", "kimi-k3.1-pro-free", "qwen-4-max-free",
	"qwen-3.8-max-free", "deepseek-v4.1-flash", "glm-5.3", "glm-5.4",
	"glm-5.3-flash", "kimi-k3.1-pro", "qwen-4-max", "qwen-3.8-max",
}

// ---- stats -------------------------------------------------------------

type entry struct {
	Time   time.Time `json:"time"`
	Model  string    `json:"model"`
	Status int       `json:"status"`
	Millis int64     `json:"ms"`
	Stream bool      `json:"stream"`
	Tokens int       `json:"tokens"`
	Bytes  int       `json:"bytes"`
	Err    string    `json:"error,omitempty"`
}

type modelStat struct {
	Calls  int `json:"calls"`
	Tokens int `json:"tokens"`
	Errors int `json:"errors"`
}

type stats struct {
	mu      sync.Mutex
	started time.Time
	total   int
	errors  int
	tokens  int
	bytes   int
	byModel map[string]*modelStat
	recent  []entry // newest last
}

func newStats() *stats {
	return &stats{started: time.Now(), byModel: map[string]*modelStat{}}
}

const recentMax = 80

func (s *stats) add(e entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.total++
	s.tokens += e.Tokens
	s.bytes += e.Bytes
	if e.Status >= 400 || e.Err != "" {
		s.errors++
	}
	m := s.byModel[e.Model]
	if m == nil {
		m = &modelStat{}
		s.byModel[e.Model] = m
	}
	m.Calls++
	m.Tokens += e.Tokens
	if e.Status >= 400 || e.Err != "" {
		m.Errors++
	}
	s.recent = append(s.recent, e)
	if len(s.recent) > recentMax {
		s.recent = s.recent[len(s.recent)-recentMax:]
	}
}

func (s *stats) snapshot() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()

	perModel := make([]map[string]any, 0, len(s.byModel))
	for name, m := range s.byModel {
		perModel = append(perModel, map[string]any{
			"model": name, "calls": m.Calls, "tokens": m.Tokens, "errors": m.Errors,
		})
	}
	sort.Slice(perModel, func(i, j int) bool {
		return perModel[i]["calls"].(int) > perModel[j]["calls"].(int)
	})

	recent := make([]entry, len(s.recent))
	for i, e := range s.recent {
		recent[len(s.recent)-1-i] = e // newest first
	}

	return map[string]any{
		"uptime_s": int(time.Since(s.started).Seconds()),
		"total":    s.total,
		"errors":   s.errors,
		"tokens":   s.tokens,
		"bytes":    s.bytes,
		"models":   perModel,
		"recent":   recent,
	}
}

// ---- proxy -------------------------------------------------------------

type bodyRecorder struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
	stream bool
}

func (w *bodyRecorder) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *bodyRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.buf.Write(b)
	if w.buf.Len() > 256<<10 { // keep the tail: "usage" is in the last chunk
		tail := w.buf.Bytes()[w.buf.Len()-32<<10:]
		w.buf.Reset()
		w.buf.Write(tail)
	}
	return w.ResponseWriter.Write(b)
}

func (w *bodyRecorder) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// tokensOf returns the last "total_tokens" value in the body. Works for a
// plain JSON answer and for the final SSE chunk, which carries the usage.
func tokensOf(body []byte) int {
	key := []byte("total_tokens")
	i := bytes.LastIndex(body, key)
	if i < 0 {
		return 0
	}
	rest := body[i+len(key):]
	rest = bytes.TrimLeft(rest, "\": \t\r\n")
	n, seen := 0, false
	for _, c := range rest {
		if c < '0' || c > '9' {
			break
		}
		n, seen = n*10+int(c-'0'), true
	}
	if !seen {
		return 0
	}
	return n
}

func newProxy(upstream string, st *stats) *httputil.ReverseProxy {
	u, err := url.Parse(upstream)
	if err != nil {
		log.Fatalf("bad UPSTREAM %q: %v", upstream, err)
	}

	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = u.Scheme
			r.Out.URL.Host = u.Host
			r.Out.Host = u.Host
			r.Out.Header.Set("User-Agent", uaRewrite)
			// Ask for identity so the captured body is parseable text; these
			// payloads are small and the link is local.
			r.Out.Header.Del("Accept-Encoding")
		},
		Transport: &http.Transport{
			ForceAttemptHTTP2:     true,
			MaxIdleConnsPerHost:   32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 0, // reasoning models can think for minutes
		},
		FlushInterval: -1, // SSE: flush every write
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Printf("upstream error %s %s: %v", r.Method, r.URL.Path, err)
			st.add(entry{Time: time.Now(), Model: "-", Status: 502, Err: err.Error()})
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, `{"error":{"message":"upstream error","type":"proxy_error"}}`)
		},
	}
	return rp
}

func modelOf(body []byte) (string, bool) {
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if json.Unmarshal(body, &req) != nil {
		return "-", false
	}
	if req.Model == "" {
		return "-", req.Stream
	}
	return req.Model, req.Stream
}

func handler(rp *httputil.ReverseProxy, st *stats, dashPass string) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, r *http.Request) {
		type model struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			OwnedBy string `json:"owned_by"`
		}
		out := struct {
			Object string  `json:"object"`
			Data   []model `json:"data"`
		}{Object: "list"}
		for _, m := range models {
			out.Data = append(out.Data, model{m, "model", "ccode.si"})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(out)
	})

	authOK := func(w http.ResponseWriter, r *http.Request) bool {
		if dashPass == "" {
			return true
		}
		user, pass, ok := r.BasicAuth()
		if ok && subtle.ConstantTimeCompare([]byte(user+":"+pass),
			[]byte("admin:"+dashPass)) == 1 {
			return true
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="ccodepro"`)
		http.Error(w, "auth required", http.StatusUnauthorized)
		return false
	}

	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(st.snapshot())
	})

	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(dashboardHTML)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Dashboard + models never touch upstream.
		if r.Method == "GET" && (r.URL.Path == "/" || r.URL.Path == "/stats" ||
			r.URL.Path == "/v1/models" || r.URL.Path == "/models") {
			if r.URL.Path == "/models" {
				r.URL.Path = "/v1/models"
			}
			mux.ServeHTTP(w, r)
			return
		}

		start := time.Now()
		var body []byte
		if r.Body != nil && r.Method == "POST" {
			body, _ = io.ReadAll(io.LimitReader(r.Body, 32<<20))
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		model, stream := modelOf(body)

		rec := &bodyRecorder{ResponseWriter: w}
		rp.ServeHTTP(rec, r)

		if rec.status >= 400 {
			log.Printf("%s %s model=%s -> %d (%s)", r.Method, r.URL.Path,
				model, rec.status, bytes.TrimSpace(rec.buf.Bytes()))
		}
		e := entry{
			Time:   start,
			Model:  model,
			Status: rec.status,
			Millis: time.Since(start).Milliseconds(),
			Stream: stream,
			Bytes:  rec.buf.Len(),
		}
		if rec.status < 400 {
			e.Tokens = tokensOf(rec.buf.Bytes())
		}
		st.add(e)
	})
}

func main() {
	listen := flag.String("listen", env("LISTEN", ":8902"), "listen address")
	upstream := flag.String("upstream", env("UPSTREAM", "https://api.ccode.si"), "upstream base URL")
	flag.Parse()

	st := newStats()
	rp := newProxy(*upstream, st)
	log.Printf("ccodepro-proxy on %s -> %s (UA %s)", *listen, *upstream, uaRewrite)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           handler(rp, st, os.Getenv("DASH_PASS")),
		ReadHeaderTimeout: 15 * time.Second,
		// No WriteTimeout: SSE answers run for minutes.
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}
