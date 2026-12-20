package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"net/http"
	"time"
)

// The dashboard frontend is embedded into the binary: plain HTML/CSS/JS, no
// build step, no CDN.
//
//go:embed web
var webAssets embed.FS

// routes wires the HTTP surface: the dashboard, the JSON status, the health
// probes and the embedded assets.
func (a *App) routes() http.Handler {
	static, err := fs.Sub(webAssets, "web/static")
	if err != nil {
		log.Fatalf("embedded assets are broken: %v", err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", a.handleIndex)
	mux.HandleFunc("GET /api/status", a.handleStatus)
	mux.HandleFunc("GET /api/throughput", a.handleThroughput)
	mux.HandleFunc("GET /healthz", a.handleHealthz)
	mux.HandleFunc("GET /readyz", a.handleReadyz)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	return mux
}

func (a *App) handleIndex(w http.ResponseWriter, _ *http.Request) {
	index, err := fs.ReadFile(webAssets, "web/index.html")
	if err != nil {
		http.Error(w, "dashboard assets are missing", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if _, err := w.Write(index); err != nil {
		log.Printf("could not write index: %v", err)
	}
}

func (a *App) handleStatus(w http.ResponseWriter, _ *http.Request) {
	status, ready := a.Snapshot()
	if status == nil {
		status = &StatusResponse{
			GeneratedAt:  time.Now().UTC(),
			PollInterval: a.cfg.PollInterval.String(),
			Ready:        false,
			Uplinks:      a.effectiveUplinks(),
			History:      []SwitchEvent{},
			Clients:      []ClientView{},
			Routers:      []RouterView{},
			Latency:      []LatencyView{},
			Tunnels:      []TunnelView{},
		}
	}
	status.Ready = ready
	writeJSON(w, http.StatusOK, status)
}

// handleThroughput answers GET /api/throughput?range=1h|24h|30d with the
// throughput series of every labelled uplink and tunnel.
func (a *App) handleThroughput(w http.ResponseWriter, r *http.Request) {
	rng := r.URL.Query().Get("range")
	if rng == "" {
		rng = range1h
	}
	switch rng {
	case range1h, range24h, range30d:
	default:
		http.Error(w, "range must be one of 1h, 24h, 30d", http.StatusBadRequest)
		return
	}
	writeJSON(w, http.StatusOK, a.Throughput(rng))
}

// handleHealthz is the liveness probe: the process is up and serving.
func (a *App) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte("ok\n")); err != nil {
		log.Printf("could not write health response: %v", err)
	}
}

// handleReadyz is the readiness probe: the first poll of all routers completed.
// The routers themselves may well be unreachable - the dashboard then simply
// reports that as data.
func (a *App) handleReadyz(w http.ResponseWriter, _ *http.Request) {
	_, ready := a.Snapshot()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if !ready {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte("waiting for the first poll\n"))
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ready\n"))
}

func writeJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		log.Printf("could not write json response: %v", err)
	}
}
