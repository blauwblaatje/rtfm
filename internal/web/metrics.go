package web

import (
	"cmp"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"rtfm/internal/fixture"
	"rtfm/internal/metrics"
)

var (
	requests = metrics.NewCounter("rtfm_http_requests_total",
		"HTTP requests, by method, route (the pattern that matched, \"none\" for none) and status code.", "method", "route", "code")
	requestTime = metrics.NewHistogram("rtfm_http_request_duration_seconds", "Time to answer an HTTP request, by route.",
		metrics.DurationBuckets, "route")
	loads = metrics.NewCounter("rtfm_tournaments_loaded_total",
		"Tournaments loaded from a sanctioning application, by result: ok, error (a sheet couldn't be read or understood).", "result")
	loadTime = metrics.NewHistogram("rtfm_tournament_load_duration_seconds",
		"Time to load a tournament, Google Sheets downloads included.", metrics.DurationBuckets)
	sheets = metrics.NewCounter("rtfm_sheets_total",
		"Sheets given when loading, by sheet (sanctioning, infopack), source (link, file) and result (ok, error).", "sheet", "source", "result")
	fetches   = metrics.NewCounter("rtfm_google_sheets_fetches_total", "Google Sheets downloads, by result: ok, error.", "result")
	fetchTime = metrics.NewHistogram("rtfm_google_sheets_fetch_duration_seconds", "Time to download a Google Sheet.",
		metrics.DurationBuckets)
	filesMade = metrics.NewCounter("rtfm_files_made_total",
		"Files made for download, by file (statsbook, java, zip) and result (ok, error).", "file", "result")
	zipGames = metrics.NewCounter("rtfm_zip_games_total", "Games in the zips made.")
	lineups  = metrics.NewCounter("rtfm_lineups_total",
		"Line-ups sent by teams on their team page, by result: ok, refused (closed, or not valid).", "result")
	rosterFills = metrics.NewCounter("rtfm_crew_fills_total",
		"Crews filled in from a roster, by source (wftda, wftda_file, list) and result (ok, error).", "source", "result")
	rosterDownloads = metrics.NewCounter("rtfm_wftda_roster_downloads_total",
		"Downloads of WFTDA's roster of certified officials, by result: ok, error.", "result")
	saveErrors = metrics.NewCounter("rtfm_save_errors_total", "Tournaments that couldn't be written to disk.")
	deleted    = metrics.NewCounter("rtfm_tournaments_deleted_total", "Tournaments deleted by their organisers.")
	expired    = metrics.NewCounter("rtfm_tournaments_expired_total", "Tournaments forgotten after the keep time (-keep).")
	browserErr = metrics.NewCounter("rtfm_browser_errors_total",
		"Errors a page ran into in the browser and reported, by page: organiser, team.", "page")
)

// Metrics adds the gauges that ask the site: tournaments in memory and on
// disk, and the blank statsbooks there are.
func (s *Site) Metrics() {
	metrics.NewGaugeFunc("rtfm_tournaments_in_memory", "Tournaments held in memory.", func() float64 {
		s.mu.Lock()
		defer s.mu.Unlock()
		return float64(len(s.events))
	})
	metrics.NewGaugeFunc("rtfm_tournaments", "Tournaments kept on disk (-data).", func() float64 { return float64(s.kept()) })
	metrics.NewGaugeFunc("rtfm_blank_statsbooks", "Blank statsbooks there are to fill in (0: statsbook downloads fail).", func() float64 {
		return float64(len(s.blanks()))
	})
}

// timedFetch counts and times the Google Sheets downloads.
func timedFetch(f fixture.Fetch) fixture.Fetch {
	return func(url string) ([]byte, error) {
		start := time.Now()
		data, err := f(url)
		fetchTime.Since(start)
		fetches.Inc(result(err))
		return data, err
	}
}

// kindOf is a game file's kind for rtfm_files_made_total.
func kindOf(file string) string {
	if file == "statsbook.xlsx" {
		return "statsbook"
	}
	return "java"
}

func result(err error) string {
	if err != nil {
		return "error"
	}
	return "ok"
}

// route is the pattern that matched r without its method ("/t/{id}/crews"),
// so the metrics have one series per page or call, not per tournament.
func route(r *http.Request) string {
	p := r.Pattern
	if i := strings.IndexByte(p, ' '); i >= 0 {
		p = p[i+1:]
	}
	return cmp.Or(p, "none")
}

// kept is the number of tournaments on disk.
func (s *Site) kept() int {
	if s.cfg.Data == "" {
		return 0
	}
	list, _ := filepath.Glob(filepath.Join(s.cfg.Data, "*.json"))
	n := 0
	for _, f := range list {
		if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() {
			n++
		}
	}
	return n
}

// method is r's method, or "other" for one the site doesn't use (anyone
// can send any).
func method(r *http.Request) string {
	switch r.Method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE":
		return r.Method
	}
	return "other"
}
