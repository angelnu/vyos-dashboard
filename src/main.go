// vyos-dashboard is a strictly read-only status dashboard for one or two VyOS
// routers: VyOS version/hostname, VRRP role, active WAN (default route) with
// failover history, DHCP clients with their per-client traffic, and interface
// state/counters.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)

	cfg, err := LoadConfig(os.Getenv)
	if err != nil {
		log.Fatalf("configuration error: %v", err)
	}

	app, err := NewApp(cfg)
	if err != nil {
		log.Fatalf("could not start: %v", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	for _, r := range cfg.Routers {
		log.Printf("router %s: %s", r.Name, r.URL)
	}
	if len(cfg.Uplinks) == 0 {
		log.Printf("no uplinks configured: uplinks are labelled by their next-hop address")
	}
	for _, u := range cfg.Uplinks {
		detail := "next-hop " + u.NextHop
		if u.Interface != "" {
			detail += ", interface " + u.Interface
		}
		if u.PingTarget != u.NextHop {
			detail += ", ping " + u.PingTarget
		}
		log.Printf("uplink %s: %s", u.Label, detail)
	}
	if len(cfg.Wireguard) > 0 {
		log.Printf("wireguard interfaces: %s", strings.Join(cfg.Wireguard, ", "))
	} else {
		log.Printf("no wireguard interfaces configured: auto-detecting from show interfaces wireguard")
	}
	if file := cfg.DataFile(); file != "" {
		log.Printf("failover history file: %s", file)
	}
	if file := cfg.SampleFile(); file != "" {
		log.Printf("throughput/latency sample file: %s", file)
	}

	app.Start(ctx)

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("shutdown: %v", err)
		}
	}()

	log.Printf("listening on %s", cfg.ListenAddr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}
