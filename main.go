package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	flags "github.com/jessevdk/go-flags"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	maxHostLength = 253
)

var opts struct {
	Listen  string `short:"l" long:"listen" description:"Listen address" value-name:"[HOST]:PORT" default:":9605"`
	Period  uint   `short:"p" long:"period" description:"Period in seconds, should match Prometheus scrape interval" value-name:"SECS" default:"60"`
	Fping   string `short:"f" long:"fping"  description:"Fping binary path" value-name:"PATH" default:"/usr/bin/fping"`
	Count   uint   `short:"c" long:"count"  description:"Number of pings to send at each period" value-name:"N" default:"20"`
	Version bool   `long:"version" description:"Show version"`
}

var (
	buildVersion = "dev"
	buildCommit  = "none"
	buildDate    = "unknown"
)

// validateHost verifies that a raw `?target=` value is a safe printable-ASCII
// host or IP literal that cannot inject whitespace, control characters, or CLI
// flags into fping's argument vector.
func validateHost(raw string) error {
	if raw == "" {
		return errors.New("target must not be empty")
	}
	if len(raw) > maxHostLength {
		return fmt.Errorf("target exceeds maximum length of %d bytes", maxHostLength)
	}
	if !utf8.ValidString(raw) {
		return errors.New("target must be valid UTF-8")
	}
	if raw[0] == '-' {
		return errors.New("target must not start with '-'")
	}
	if strings.ContainsAny(raw, "[]") {
		return errors.New("bracketed IPv6 literals are not supported; use bare address e.g. ::1")
	}
	for i := range len(raw) {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return errors.New("target must contain only printable ASCII characters without whitespace")
		}
	}
	return nil
}

// --- HTTP Handlers ---

const landingPageHTML = `<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>fping-exporter</title></head>
<body>
<h1>fping-exporter</h1>
<ul>
  <li><a href="metrics">Exporter metrics</a></li>
  <li><a href="probe?target=127.0.0.1">Probe 127.0.0.1</a></li>
</ul>
</body>
</html>
`

func landingHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, landingPageHTML)
}

func probeHandler(w http.ResponseWriter, r *http.Request) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid query string: %v", err), http.StatusBadRequest)
		return
	}
	if len(q["target"]) > 1 {
		http.Error(w, "duplicate target parameter", http.StatusBadRequest)
		return
	}
	host := q.Get("target")
	if err := validateHost(host); err != nil {
		http.Error(w, fmt.Sprintf("invalid target parameter: %v", err), http.StatusBadRequest)
		return
	}

	target := GetTarget(
		WorkerSpec{
			period: time.Second * time.Duration(opts.Period),
			count:  opts.Count,
		},
		TargetSpec{
			host: host,
		},
	)

	h := promhttp.HandlerFor(target.registry, promhttp.HandlerOpts{})
	h.ServeHTTP(w, r)
}

func newServeMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", landingHandler)
	mux.Handle("GET /metrics", promhttp.Handler())
	mux.HandleFunc("GET /probe", probeHandler)
	return mux
}

func main() {
	if _, err := flags.Parse(&opts); err != nil {
		os.Exit(0)
	}
	if opts.Version {
		fmt.Printf("fping-exporter %v (commit %v, built %v)\n", buildVersion, buildCommit, buildDate)
		os.Exit(0)
	}
	if _, err := os.Stat(opts.Fping); os.IsNotExist(err) {
		fmt.Printf("could not find fping at %q\n", opts.Fping)
		os.Exit(1)
	}
	log.Fatal(http.ListenAndServe(opts.Listen, newServeMux()))
}
