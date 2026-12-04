// Command rtfm runs RTFM, the Roller derby Tournament Fixture Maker: a
// website that turns a WFTDA sanctioning application (and an infopack) into
// pre-game statsbooks and CRG scoreboard game files.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
	_ "time/tzdata" // the venues' time zones, also in a container without them

	"rtfm/internal/logs"
	"rtfm/internal/metrics"
	"rtfm/internal/web"
)

// version is set by the build.
var version = "dev"

func main() {
	addr := flag.String("addr", cmp.Or(os.Getenv("RTFM_ADDR"), ":4200"), "address to listen on (RTFM_ADDR)")
	blank := flag.String("blank", cmp.Or(os.Getenv("RTFM_BLANK"), "blank"), "folder with WFTDA's blank statsbooks, .xlsx (RTFM_BLANK)")
	logDir := flag.String("logs", cmp.Or(os.Getenv("RTFM_LOGS"), "logs"), "log folder: rtfm.log, and <id>.log per tournament (RTFM_LOGS)")
	data := flag.String("data", cmp.Or(os.Getenv("RTFM_DATA"), "data"), "folder to keep loaded tournaments in; -data= keeps them in memory only, gone on a restart (RTFM_DATA)")
	keep := flag.Duration("keep", envDuration("RTFM_KEEP", 60*24*time.Hour), "how long a loaded tournament is kept (RTFM_KEEP)")
	metricsAddr := flag.String("metrics", cmp.Or(os.Getenv("RTFM_METRICS"), ":9200"), "address to serve Prometheus metrics on, at /metrics; \"off\" for none (RTFM_METRICS)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	health := flag.Bool("health", false, "check that the rtfm on -addr answers, exit 0 if so (the container's health check)")
	flag.Parse()
	if *showVersion {
		fmt.Println("rtfm", version)
		return
	}
	if *health {
		host, port, _ := net.SplitHostPort(*addr)
		c := &http.Client{Timeout: 3 * time.Second}
		resp, err := c.Get("http://" + net.JoinHostPort(cmp.Or(host, "127.0.0.1"), port) + "/healthz")
		if err != nil || resp.StatusCode != http.StatusOK {
			os.Exit(1)
		}
		return
	}
	lg, err := logs.Open(*logDir, os.Stderr)
	if err != nil {
		log.Fatal(err)
	}
	site, err := web.New(web.Config{Blank: *blank, Data: *data, Keep: *keep, Logs: lg})
	if err != nil {
		log.Fatal(err)
	}
	site.Metrics()
	metrics.NewGauge("rtfm_build_info", "Always 1, with the version running.", "version").Set(1, version)
	if *metricsAddr != "off" && *metricsAddr != "" {
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", metrics.Default.Handler())
		msrv := &http.Server{Addr: *metricsAddr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, WriteTimeout: time.Minute}
		go func() {
			if err := msrv.ListenAndServe(); err != nil {
				lg.Printf("", "metrics on %s: %v", *metricsAddr, err)
			}
		}()
	}
	srv := &http.Server{Addr: *addr, Handler: site.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 2 * time.Minute, WriteTimeout: 5 * time.Minute}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				site.Clean()
			}
		}
	}()
	go func() {
		<-ctx.Done()
		shut, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(shut)
	}()
	blanks, _ := filepath.Glob(filepath.Join(*blank, "*.xlsx"))
	lg.Printf("", "rtfm %s: listening on %s, metrics on %s; %d blank statsbooks in %q, tournaments kept in %q, logs in %q", version, *addr, *metricsAddr, len(blanks), *blank, *data, *logDir)
	if *data == "" {
		lg.Printf("", "WARNING: -data is empty: tournaments are kept in memory only, and gone on a restart")
	}
	if len(blanks) == 0 {
		lg.Printf("", "WARNING: no blank statsbook in %q: statsbook downloads won't work (set -blank or RTFM_BLANK)", *blank)
	}
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func envDuration(name string, def time.Duration) time.Duration {
	if d, err := time.ParseDuration(os.Getenv(name)); err == nil {
		return d
	}
	return def
}
