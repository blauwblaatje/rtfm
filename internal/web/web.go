// Package web is RTFM's website: paste a sanctioning application (and an
// infopack), pick the teams of bracket games and each game's crew, download
// pre-game statsbooks and Java scoreboard game files.
package web

import (
	"bytes"
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"crgformat"
	"crgformat/crews"
	"crgformat/replay"
	"crgformat/rulesets"

	"rtfm/internal/fixture"
	"rtfm/internal/logs"
)

//go:embed static templates
var files embed.FS

// Config is how the site runs.
type Config struct {
	// Blank is the folder with WFTDA's blank statsbooks: any .xlsx in it is
	// offered, named after its file ("wftda-statsbook-full-A4").
	Blank string
	// Data is where loaded tournaments are kept, so they outlive a restart
	// ("" keeps them in memory only).
	Data string
	// Keep is how long a loaded tournament is kept.
	Keep time.Duration
	// Fetch downloads Google Sheets (fixture.FetchSheet, or a test's).
	Fetch fixture.Fetch
	// Logs: everything to logs/rtfm.log, and per tournament to logs/<id>.log.
	Logs *logs.Logs
	// Roster downloads WFTDA's roster of certified officials
	// (fixture.FetchRoster, or a test's).
	Roster func() ([]byte, error)
}

// Site serves RTFM.
type Site struct {
	cfg  Config
	v    *crgformat.Validators
	tmpl *template.Template

	mu      sync.Mutex
	events  map[string]*fixture.Event
	links   map[string]string // a team link's or public calendar's token -> its tournament's id
	deleted map[string]bool   // tournaments deleted since the start: a save still under way mustn't bring one back

	saveMu sync.Mutex // tournaments being written to disk

	rosterMu sync.Mutex
	roster   fixture.Roster // WFTDA's, as last downloaded
	rosterAt time.Time
}

// New makes the site.
func New(cfg Config) (*Site, error) {
	v, err := crgformat.NewValidators()
	if err != nil {
		return nil, err
	}
	if cfg.Fetch == nil {
		cfg.Fetch = fixture.FetchSheet
	}
	cfg.Fetch = timedFetch(cfg.Fetch)
	if cfg.Roster == nil {
		cfg.Roster = fixture.FetchRoster
	}
	if cfg.Logs == nil {
		cfg.Logs, _ = logs.Open("", os.Stderr)
	}
	if cfg.Keep == 0 {
		cfg.Keep = 60 * 24 * time.Hour
	}
	tmpl, err := template.ParseFS(files, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s := &Site{cfg: cfg, v: v, tmpl: tmpl, events: map[string]*fixture.Event{}, links: map[string]string{},
		deleted: map[string]bool{}}
	if cfg.Data != "" {
		if err := os.MkdirAll(cfg.Data, 0o755); err != nil {
			return nil, err
		}
		// What a crash left halfway: the tournament before it is still there.
		left, _ := filepath.Glob(filepath.Join(cfg.Data, "*.tmp"))
		for _, f := range left {
			os.Remove(f)
		}
		s.indexLinks()
	}
	return s, nil
}

// indexLinks finds the team links and public calendars of the tournaments
// kept on disk, so they work after a restart.
func (s *Site) indexLinks() {
	list, _ := filepath.Glob(filepath.Join(s.cfg.Data, "*.json"))
	for _, f := range list {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var ev struct {
			ID       string         `json:"id"`
			Links    map[int]string `json:"links"`
			Calendar string         `json:"calendarLink"`
		}
		if json.Unmarshal(data, &ev) != nil || !idRe.MatchString(ev.ID) {
			continue
		}
		if ev.Calendar != "" {
			s.links[ev.Calendar] = ev.ID
		}
		for _, token := range ev.Links {
			s.links[token] = ev.ID
		}
	}
}

// linked gives a tournament's teams links and a public calendar (one
// loaded before there were any), keeps it if that made any, and knows them.
func (s *Site) linked(ev *fixture.Event) {
	if ev.EnsureLinks() {
		s.save(ev)
	}
	s.mu.Lock()
	for _, token := range ev.TeamLinks() {
		s.links[token] = ev.ID
	}
	s.links[ev.CalendarToken()] = ev.ID
	s.mu.Unlock()
}

// Handler is the site's HTTP handler.
func (s *Site) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(files, "static")
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("POST /load", s.load)
	mux.HandleFunc("GET /t/{id}", s.withEvent(s.page))
	mux.HandleFunc("GET /t/{id}/data.json", s.withEvent(s.data))
	mux.HandleFunc("GET /t/{id}/game/{no}/{file}", s.withEvent(s.gameFile))
	mux.HandleFunc("POST /t/{id}/all.zip", s.withEvent(s.all))
	mux.HandleFunc("PUT /t/{id}/games/{no}", s.withEvent(s.putChoice))
	mux.HandleFunc("PATCH /t/{id}/games/{no}", s.withEvent(s.patchChoice))
	mux.HandleFunc("PUT /t/{id}/games/{no}/lineups", s.withEvent(s.putLineupMode))
	mux.HandleFunc("PUT /t/{id}/settings", s.withEvent(s.putSettings))
	mux.HandleFunc("DELETE /t/{id}", s.withEvent(s.deleteEvent))
	mux.HandleFunc("DELETE /t/{id}/games", s.withEvent(s.clearChoices))
	mux.HandleFunc("POST /t/{id}/teams/{no}/link", s.withEvent(s.newLink))
	mux.HandleFunc("POST /t/{id}/calendar/link", s.withEvent(s.newCalendarLink))
	mux.HandleFunc("GET /calendar/{file}", s.calendar)
	mux.HandleFunc("GET /t/{id}/crews", s.withEvent(s.getCrews))
	mux.HandleFunc("PUT /t/{id}/crews", s.withEvent(s.putCrews))
	mux.HandleFunc("POST /t/{id}/crews/roster", s.withEvent(s.fillFromRoster))
	mux.HandleFunc("POST /t/{id}/crews/list", s.withEvent(s.fillFromList))
	mux.HandleFunc("POST /log", s.clientLog)
	mux.HandleFunc("POST /t/{id}/log", s.clientLog)
	mux.HandleFunc("GET /team/{token}", s.withTeam(s.teamPage))
	mux.HandleFunc("GET /team/{token}/data.json", s.withTeam(s.teamData))
	mux.HandleFunc("PUT /team/{token}/game/{no}", s.withTeam(s.putLineup))
	mux.HandleFunc("POST /team/{token}/log", s.withTeam(s.teamLog))
	return s.logRequests(securityHeaders(mux))
}

// logf logs for a tournament ("" for none).
func (s *Site) logf(id, format string, args ...any) { s.cfg.Logs.Printf(id, format, args...) }

// logRequests logs every request with its answer and time; a failed one
// with what it answered, and one about a tournament in its log too; and
// counts it in the metrics.
func (s *Site) logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(rec, r)
		rt := route(r)
		requests.Inc(method(r), rt, strconv.Itoa(rec.status))
		requestTime.Since(start, rt)
		if r.URL.Path == "/healthz" || strings.HasPrefix(r.URL.Path, "/static/") && rec.status < 400 {
			return
		}
		id, uri := "", r.URL.RequestURI()
		if m := pathID.FindStringSubmatch(r.URL.Path); m != nil {
			id = m[1]
		}
		if m := linkPath.FindStringSubmatch(r.URL.Path); m != nil {
			s.mu.Lock()
			id = s.links[m[1]]
			s.mu.Unlock()
			uri = strings.Replace(uri, m[1], "<link>", 1) // the team's or calendar's secret
		}
		msg := fmt.Sprintf("%s %s %d %s %dB", r.Method, uri, rec.status, time.Since(start).Round(time.Millisecond), rec.size)
		if rec.status >= 400 && rec.errBody.Len() > 0 {
			msg += ": " + strings.TrimSpace(rec.errBody.String())
		}
		if loc := rec.Header().Get("Location"); rec.status == http.StatusSeeOther && strings.Contains(loc, "error=") {
			if u, err := url.Parse(loc); err == nil {
				msg += " -> error: " + u.Query().Get("error")
			}
		}
		s.mu.Lock()
		_, known := s.events[id]
		s.mu.Unlock()
		if id != "" && !known {
			// deleted, or never there: rtfm.log only, so no log of its own comes (back)
			msg, id = "["+id+"] "+msg, ""
		}
		s.logf(id, "%s", msg)
	})
}

var pathID = regexp.MustCompile(`^/t/([0-9a-f]{10})(?:/|$)`)

type recorder struct {
	http.ResponseWriter
	status  int
	size    int
	errBody bytes.Buffer
}

func (r *recorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }
func (r *recorder) Write(b []byte) (int, error) {
	if r.status >= 400 && r.errBody.Len() < 500 {
		r.errBody.Write(b[:min(len(b), 500-r.errBody.Len())])
	}
	r.size += len(b)
	return r.ResponseWriter.Write(b)
}

// clientLog takes an error the page ran into in the browser, so it is in
// the logs too.
func (s *Site) clientLog(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !idRe.MatchString(id) {
		id = ""
	}
	s.browserLog(w, r, id, "")
}

// browserLog logs an error a page ran into, for a tournament ("" for
// none), from a team's page (team: its name) or the organisers'.
func (s *Site) browserLog(w http.ResponseWriter, r *http.Request, id, team string) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	var e struct {
		Message, Source, Stack, Page, Agent string
		Line, Column                        int
	}
	if json.Unmarshal(body, &e) != nil {
		http.Error(w, "bad log", http.StatusBadRequest)
		return
	}
	if team != "" {
		browserErr.Inc("team")
	} else {
		browserErr.Inc("organiser")
	}
	clean := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " | ") }
	page := clean(e.Page)
	if team != "" {
		page = "the team page of " + team // not its link: that's the team's secret
	}
	s.logf(id, "BROWSER ERROR on %s: %s (%s:%d:%d) stack: %s agent: %s", page, clean(e.Message), clean(e.Source),
		e.Line, e.Column, clean(e.Stack), clean(e.Agent))
	w.WriteHeader(http.StatusNoContent)
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:")
		h.ServeHTTP(w, r)
	})
}

// --- pages ---------------------------------------------------------------------------

func (s *Site) home(w http.ResponseWriter, r *http.Request) {
	s.render(w, "home.html", map[string]any{"Error": r.URL.Query().Get("error")})
}

func (s *Site) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		s.logf("", "page %s: %v", name, err)
		http.Error(w, "page error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(buf.Bytes())
}

// load reads the sanctioning application and the infopack, each a Google
// Sheets link or an uploaded file, and goes to the tournament's page.
func (s *Site) load(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	start := time.Now()
	fail := func(err error) {
		loads.Inc("error")
		loadTime.Since(start)
		http.Redirect(w, r, "/?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
	}
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		fail(err)
		return
	}
	app, err := s.input(r, "sanction")
	if err != nil {
		s.logf("", "loading: sanctioning application: %v", err)
		fail(fmt.Errorf("sanctioning application: %w", err))
		return
	}
	if app == nil {
		fail(errors.New("paste the sanctioning application's link, or choose its file"))
		return
	}
	info, err := s.input(r, "infopack")
	if err != nil {
		s.logf("", "loading: infopack: %v", err)
		fail(fmt.Errorf("infopack: %w", err))
		return
	}
	id := fixture.NewID()
	from := func(field string) string {
		if f, h, err := r.FormFile(field + "File"); err == nil {
			f.Close()
			return fmt.Sprintf("file %q (%d bytes)", h.Filename, h.Size)
		}
		return strings.TrimSpace(r.FormValue(field))
	}
	s.logf(id, "loading: sanctioning application %s, infopack %s", from("sanction"), cmp.Or(from("infopack"), "none"))
	ev, err := fixture.Load(app, info, s.cfg.Fetch, fixture.Options{ID: id, Logf: s.cfg.Logs.For(id)})
	if err != nil {
		s.logf(id, "loading FAILED: %v", err)
		fail(err)
		return
	}
	s.mu.Lock()
	s.events[ev.ID] = ev
	s.mu.Unlock()
	s.linked(ev)
	loads.Inc("ok")
	loadTime.Since(start)
	s.logf(ev.ID, "loaded %q: %d teams, %d games, %d crews", ev.T.Name, len(ev.Teams), len(ev.T.Games), len(ev.Crews))
	http.Redirect(w, r, "/t/"+ev.ID, http.StatusSeeOther)
}

// input is a form's link (field) or file (field+"File"); nil if neither.
func (s *Site) input(r *http.Request, field string) (data []byte, err error) {
	source := "link"
	defer func() {
		if data != nil || err != nil {
			sheet := field
			if field == "sanction" {
				sheet = "sanctioning"
			}
			sheets.Inc(sheet, source, result(err))
		}
	}()
	if f, _, err := r.FormFile(field + "File"); err == nil {
		defer f.Close()
		data, err := io.ReadAll(io.LimitReader(f, 32<<20))
		source = "file"
		if err != nil {
			return nil, err
		}
		if len(data) > 0 {
			if !bytes.HasPrefix(data, []byte("PK")) {
				return nil, errors.New("that file isn't an .xlsx spreadsheet")
			}
			return data, nil
		}
		source = "link" // an empty file: the link counts
	}
	link := strings.TrimSpace(r.FormValue(field))
	if link == "" {
		return nil, nil
	}
	return s.cfg.Fetch(link)
}

func (s *Site) withEvent(f func(http.ResponseWriter, *http.Request, *fixture.Event)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ev := s.event(r.PathValue("id"))
		if ev == nil {
			http.Redirect(w, r, "/?error="+url.QueryEscape("That tournament isn't here (any more): load it again."), http.StatusSeeOther)
			return
		}
		f(w, r, ev)
	}
}

func (s *Site) page(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	s.render(w, "tournament.html", map[string]any{"Event": ev, "Java": fixture.JavaVersion, "Keep": keepText(s.cfg.Keep)})
}

// keepText is how long tournaments are kept, as the page says it: "60 days".
func keepText(d time.Duration) string {
	if days := int(d.Hours() / 24); days >= 2 {
		return fmt.Sprintf("%d days", days)
	}
	return fmt.Sprintf("%d hours", int(d.Hours()))
}

// EventView is what the tournament page shows.
type EventView struct {
	ID       string         `json:"id"`
	Name     string         `json:"name"`
	Dates    string         `json:"dates"`
	Venue    string         `json:"venue"`
	Host     string         `json:"host"`
	Teams    []TeamView     `json:"teams"`
	Games    []GameView     `json:"games"`
	Crews    []CrewView     `json:"crews"`
	Notes    []string       `json:"notes"`
	Rulesets []string       `json:"rulesets"`
	Blanks   []string       `json:"blanks"`
	Java     string         `json:"java"`
	Loaded   time.Time      `json:"loaded"`
	Missing  map[int]string `json:"missing"`
	Settings SettingsView   `json:"settings"`
	Calendar string         `json:"calendar"` // the public calendar: "/calendar/<token>.ics"
}

// TeamView is a team with its charter.
type TeamView struct {
	No      int      `json:"no"`
	Name    string   `json:"name"`
	Charter string   `json:"charter,omitempty"` // the charter's league and team
	Skaters int      `json:"skaters"`
	Colors  []string `json:"colors"`
	Missing string   `json:"missing,omitempty"`
	Link    string   `json:"link,omitempty"` // the team's own page: "/team/<token>"
}

// GameView is a game on the schedule.
type GameView struct {
	No      int            `json:"no"`
	Date    string         `json:"date"`
	Time    string         `json:"time"`
	Track   string         `json:"track"`
	Type    string         `json:"type"`
	Notes   string         `json:"notes"`
	Sides   [2]string      `json:"sides"`
	Fixed   [2]bool        `json:"fixed"`
	Default fixture.Choice `json:"default"`
	Choice  fixture.Choice `json:"choice"` // what's used: the organiser's choice over the defaults
	Stored  fixture.Choice `json:"stored"` // the organiser's choice, when Picked
	Picked  bool           `json:"picked"`
	Lineups [2]*LineupView `json:"lineups"` // what the teams said through their links
	Benches [2]string      `json:"benches"` // each side's bench, once the home team picked
	// Lineup is whether the teams can change their line-ups: Mode auto
	// (until Closes, by the venue's clock), open or closed.
	Lineup LineupStateView `json:"lineup"`
}

// LineupStateView is whether a game's line-ups can be changed.
type LineupStateView struct {
	Mode   string `json:"mode"`
	Open   bool   `json:"open"`
	Closes string `json:"closes,omitempty"`
}

// LineupView is what a team said about a game, in short.
type LineupView struct {
	Skaters int       `json:"skaters"`
	Captain string    `json:"captain,omitempty"` // "Name #12"
	Bench   string    `json:"bench,omitempty"`
	Color   string    `json:"color,omitempty"`
	Updated time.Time `json:"updated"`
}

func (s *Site) lineupView(ev *fixture.Event, team int, l *fixture.Lineup) *LineupView {
	if l == nil {
		return nil
	}
	v := &LineupView{Skaters: len(l.Skaters), Bench: l.Bench, Color: l.Color, Updated: l.Updated}
	if l.Captain != "" {
		v.Captain = "#" + l.Captain
		if lt := ev.Teams[team]; lt != nil {
			for _, sk := range lt.Skaters {
				if strings.TrimSpace(sk.Number) == l.Captain {
					v.Captain = strings.TrimSpace(sk.Name + " #" + l.Captain)
				}
			}
		}
	}
	return v
}

// CrewView is a crew from the infopack.
type CrewView struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Officials int      `json:"officials"`
	Heads     []string `json:"heads"`
	Games     []string `json:"games"`
}

func (s *Site) data(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	t := ev.T
	v := EventView{ID: ev.ID, Name: t.Name, Dates: t.Dates, Venue: strings.Trim(strings.Join([]string{t.Venue.Name, t.Venue.City, t.Venue.Country}, ", "), ", "),
		Host: t.HostLeague, Notes: append([]string{}, ev.Notes...), Java: fixture.JavaVersion, Loaded: ev.Loaded, Blanks: s.blanks(),
		Missing: ev.Missing, Settings: settingsView(ev), Calendar: "/calendar/" + ev.CalendarToken() + ".ics", Teams: []TeamView{}, Games: []GameView{}, Crews: []CrewView{}, Rulesets: []string{}}
	if v.Missing == nil {
		v.Missing = map[int]string{}
	}
	for _, p := range rulesets.Presets {
		v.Rulesets = append(v.Rulesets, p.Name)
	}
	links := ev.TeamLinks()
	for _, tm := range t.Teams {
		tv := TeamView{No: tm.No, Name: tm.Name, Missing: ev.Missing[tm.No], Colors: []string{}}
		if token := links[tm.No]; token != "" {
			tv.Link = "/team/" + token
		}
		if lt := ev.Teams[tm.No]; lt != nil {
			tv.Charter = strings.Trim(lt.League+" - "+lt.TeamName, " -")
			tv.Skaters = len(lt.Skaters)
			tv.Colors = append(tv.Colors, lt.UniformColors...)
		}
		v.Teams = append(v.Teams, tv)
	}
	for _, g := range ev.Games() {
		gv := GameView{No: g.No, Date: g.Date, Time: g.Time, Track: g.Track, Type: g.Type, Notes: g.Notes,
			Sides: g.Sides, Fixed: g.Fixed, Default: g.Default, Choice: g.Choice, Stored: g.Stored, Picked: g.Picked}
		for i, l := range g.Lineups {
			gv.Lineups[i] = s.lineupView(ev, g.Choice.Teams[i], l)
		}
		if l := g.Lineups[0]; l != nil && l.Bench != "" {
			gv.Benches = [2]string{l.Bench, ev.OtherBench(l.Bench)}
		}
		gv.Lineup = LineupStateView{Mode: g.LineupState.Mode, Open: g.LineupState.Open}
		if !g.LineupState.Closes.IsZero() {
			gv.Lineup.Closes = ev.FormatTime(g.LineupState.Closes)
		}
		v.Games = append(v.Games, gv)
	}
	for _, c := range ev.CrewList() {
		cv := CrewView{ID: c.ID, Name: c.Name, Officials: len(c.Officials), Games: append([]string{}, c.Games...), Heads: []string{}}
		for _, o := range c.Officials {
			if o.Head {
				cv.Heads = append(cv.Heads, o.Name+" ("+o.Role+")")
			}
		}
		v.Crews = append(v.Crews, cv)
	}
	writeJSON(w, v)
}

// --- downloads -----------------------------------------------------------------------

// choice is how a game is made: as chosen on the tournament page, or as a
// query says (t1, t2: team numbers; c1, c2: uniform colours; crew).
func choice(ev *fixture.Event, no int, q url.Values) fixture.Choice {
	var ch fixture.Choice
	for _, g := range ev.Games() {
		if g.No == no {
			ch = g.Choice
		}
	}
	if !q.Has("t1") {
		return ch
	}
	ch.Teams[0], _ = strconv.Atoi(q.Get("t1"))
	ch.Teams[1], _ = strconv.Atoi(q.Get("t2"))
	ch.Colors = [2]string{q.Get("c1"), q.Get("c2")}
	ch.Crew = q.Get("crew")
	return ch
}

// effective are every game's choices, by number.
func effective(ev *fixture.Event) map[int]fixture.Choice {
	out := map[int]fixture.Choice{}
	for _, g := range ev.Games() {
		out[g.No] = g.Choice
	}
	return out
}

var fileRe = regexp.MustCompile(`^(statsbook\.xlsx|java\.json)$`)

func (s *Site) gameFile(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	no, _ := strconv.Atoi(r.PathValue("no"))
	file := r.PathValue("file")
	if !fileRe.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	ch := choice(ev, no, q)
	sum, err := s.build(ev, no, ch, q.Get("rules"))
	if err != nil {
		filesMade.Inc(kindOf(file), "error")
		s.logf(ev.ID, "game %d %s: can't make it (teams %v, colours %q, crew %q): %v", no, file, ch.Teams, ch.Colors, ch.Crew, err)
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
		return
	}
	var data []byte
	name := fixture.FileName(sum)
	switch file {
	case "statsbook.xlsx":
		blank, err := s.blank(q.Get("paper"))
		if err == nil {
			data, err = fixture.Statsbook(sum, blank)
		}
		if err != nil {
			filesMade.Inc("statsbook", "error")
			s.logf(ev.ID, "game %d statsbook (%q): %v", no, q.Get("paper"), err)
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		name += ".xlsx"
		w.Header().Set("Content-Type", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet")
	default:
		if data, err = fixture.JavaGames(sum); err != nil {
			filesMade.Inc("java", "error")
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		name = "crg-game-" + strings.TrimPrefix(name, "STATS-") + ".json"
		w.Header().Set("Content-Type", "application/json")
	}
	s.logf(ev.ID, "game %d: %s (teams %v, colours %q, crew %q, %d skaters, %d officials)", no, name, ch.Teams, ch.Colors, ch.Crew,
		len(sum.Teams[0].Skaters)+len(sum.Teams[1].Skaters), len(sum.Officials))
	filesMade.Inc(kindOf(file), "ok")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", name))
	w.Write(data)
}

// all is every game whose teams are known, in one zip: the statsbooks and
// one Java scoreboard file with all the games, as chosen on the tournament
// page. The form has "rules" and "paper".
func (s *Site) all(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	choices := effective(ev)
	blank, blankErr := s.blank(r.FormValue("paper"))
	files := map[string][]byte{}
	var sums []*replay.Summary
	var skipped []string
	// games: the page's tab (a day, a crew), as "1,2,5"; empty is all. label
	// names them, in the zip's name and README.
	only := map[int]bool{}
	for _, f := range strings.Split(r.FormValue("games"), ",") {
		if no, err := strconv.Atoi(strings.TrimSpace(f)); err == nil {
			only[no] = true
		}
	}
	label := strings.TrimSpace(r.FormValue("label"))
	in := func(no int) bool { return len(only) == 0 || only[no] }
	for _, g := range ev.T.Games {
		if !in(g.No) {
			continue
		}
		ch, ok := choices[g.No]
		if !ok || ch.Teams[0] == 0 || ch.Teams[1] == 0 {
			skipped = append(skipped, fmt.Sprintf("game %d: teams not picked yet", g.No))
			continue
		}
		sum, err := s.build(ev, g.No, ch, r.FormValue("rules"))
		if err != nil {
			skipped = append(skipped, err.Error())
			continue
		}
		sums = append(sums, sum)
		prefix := fmt.Sprintf("%02d ", g.No)
		if blankErr == nil {
			sb, err := fixture.Statsbook(sum, blank)
			if err != nil {
				skipped = append(skipped, fmt.Sprintf("game %d statsbook: %v", g.No, err))
			} else {
				files["statsbooks/"+prefix+fixture.FileName(sum)+".xlsx"] = sb
			}
		}
	}
	if len(sums) == 0 {
		filesMade.Inc("zip", "error")
		http.Error(w, "no game "+cmp.Or(label, "here")+" has both teams picked", http.StatusUnprocessableEntity)
		return
	}
	java, err := fixture.JavaGames(sums...)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	files["crg-games-"+fixture.Slug(ev.T.Name)+".json"] = java
	if blankErr != nil {
		skipped = append(skipped, "statsbooks: "+blankErr.Error())
	}
	title := ev.T.Name
	if label != "" {
		title += ": " + label
	}
	readme := fmt.Sprintf("%s\n\nMade by RTFM (Roller derby Tournament Fixture Maker) on %s.\n\n"+
		"statsbooks/: a WFTDA statsbook per game with the IGRF filled in.\n"+
		"crg-games-*.json: all %d games for the CRG scoreboard %s or newer: Data Management (Settings), Import JSON.\n",
		title, time.Now().UTC().Format("2006-01-02 15:04 UTC"), len(sums), fixture.JavaVersion)
	var benches []string
	for _, g := range ev.Games() {
		if l := g.Lineups[0]; l != nil && l.Bench != "" && in(g.No) {
			name := func(side int) string {
				if tm := ev.T.TeamByNo(g.Choice.Teams[side]); tm != nil {
					return tm.Name
				}
				return g.Sides[side]
			}
			benches = append(benches, fmt.Sprintf("game %d: %s on the %s bench, %s on the %s bench", g.No, name(0), l.Bench, name(1), ev.OtherBench(l.Bench)))
		}
	}
	if len(benches) > 0 {
		readme += "\nBenches, as the home teams picked them:\n- " + strings.Join(benches, "\n- ") + "\n"
	}
	if len(skipped) > 0 {
		readme += "\nLeft out:\n- " + strings.Join(skipped, "\n- ") + "\n"
	}
	files["README.txt"] = []byte(readme)
	data, err := fixture.Zip(files)
	if err != nil {
		filesMade.Inc("zip", "error")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	filesMade.Inc("zip", "ok")
	zipGames.Add(float64(len(sums)))
	s.logf(ev.ID, "all.zip%s: %d games, %d files; left out: %s", strings.TrimSuffix(" ("+label+")", " ()"), len(sums), len(files), cmp.Or(strings.Join(skipped, "; "), "nothing"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fixture.Slug(title)+".zip"))
	w.Write(data)
}

func (s *Site) build(ev *fixture.Event, no int, ch fixture.Choice, rules string) (*replay.Summary, error) {
	return ev.Build(s.v, no, ch, rules)
}

// blanks are the blank statsbooks there are, by name.
func (s *Site) blanks() []string {
	out := []string{}
	if s.cfg.Blank == "" {
		return out
	}
	list, _ := filepath.Glob(filepath.Join(s.cfg.Blank, "*.xlsx"))
	for _, f := range list {
		out = append(out, strings.TrimSuffix(filepath.Base(f), ".xlsx"))
	}
	slices.Sort(out)
	return out
}

func (s *Site) blank(name string) ([]byte, error) {
	list := s.blanks()
	if len(list) == 0 {
		return nil, errors.New("this site has no blank WFTDA statsbook to fill in (see the README: RTFM_BLANK)")
	}
	pick := list[0]
	if slices.Contains(list, name) {
		pick = name
	}
	return os.ReadFile(filepath.Join(s.cfg.Blank, pick+".xlsx"))
}

// --- crews ----------------------------------------------------------------------------

// The roles an official can have on the IGRF (the CRG scoreboard's list).
var officialRoles = []string{"Head Non-Skating Official", "Penalty Lineup Tracker", "Penalty Tracker", "Penalty Wrangler",
	"Inside Whiteboard Operator", "Jam Timer", "Scorekeeper", "ScoreBoard Operator", "Penalty Box Manager", "Penalty Box Timer",
	"Lineup Tracker", "Non-Skating Official Alternate", "Head Referee", "Inside Pack Referee", "Jammer Referee",
	"Outside Pack Referee", "Referee Alternate"}

// CrewsAnswer is the crews, with what a change did.
type CrewsAnswer struct {
	Crews  []*crews.Crew       `json:"crews"`
	Roles  []string            `json:"roles"`
	Report *fixture.FillReport `json:"report,omitempty"`
}

func (s *Site) getCrews(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	writeJSON(w, CrewsAnswer{Crews: ev.CrewList(), Roles: officialRoles})
}

// putCrews stores the crews as edited on the page.
func (s *Site) putCrews(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	var cs []*crews.Crew
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&cs); err != nil {
		http.Error(w, "crews: "+err.Error(), http.StatusBadRequest)
		return
	}
	officials := 0
	for _, c := range cs {
		if c == nil {
			http.Error(w, "crews: an empty crew", http.StatusBadRequest)
			return
		}
		c.Name = strings.TrimSpace(c.Name)
		if c.Name == "" {
			c.Name = "Crew"
		}
		kept := c.Officials[:0]
		for _, o := range c.Officials {
			o.Name, o.Role = strings.TrimSpace(o.Name), strings.TrimSpace(o.Role)
			o.League, o.Cert, o.Pronouns = strings.TrimSpace(o.League), strings.TrimSpace(o.Cert), strings.TrimSpace(o.Pronouns)
			if o.Name == "" {
				continue // an empty row
			}
			if !slices.Contains(officialRoles, o.Role) {
				http.Error(w, fmt.Sprintf("%s: %q isn't a position on the IGRF", o.Name, o.Role), http.StatusBadRequest)
				return
			}
			kept = append(kept, o)
		}
		c.Officials = kept
		officials += len(kept)
	}
	ev.SetCrews(cs)
	s.save(ev)
	s.logf(ev.ID, "crews edited: %d crews, %d officials", len(cs), officials)
	writeJSON(w, CrewsAnswer{Crews: ev.CrewList(), Roles: officialRoles})
}

// fillFromRoster fills in league, pronouns and certification from WFTDA's
// roster of certified officials (downloaded at most every 6 hours), or
// from the roster page uploaded as "file" (saved in a browser, when WFTDA's
// site turns RTFM away).
func (s *Site) fillFromRoster(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	var roster fixture.Roster
	var err error
	source := "wftda"
	defer func() { rosterFills.Inc(source, result(err)) }()
	if f, _, ferr := r.FormFile("file"); ferr == nil {
		source = "wftda_file"
		defer f.Close()
		page, rerr := io.ReadAll(io.LimitReader(f, 32<<20))
		if roster, err = fixture.ParseRoster(page); rerr != nil {
			err = rerr
		}
	} else {
		roster, err = s.wftdaRoster(ev.ID)
	}
	if err != nil {
		s.logf(ev.ID, "WFTDA roster: %v", err)
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	s.fill(w, r, ev, roster, "WFTDA's roster")
}

// fillFromList fills in from an uploaded list of officials (.xlsx or .csv).
func (s *Site) fillFromList(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	f, h, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "choose the file with the officials", http.StatusBadRequest)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 32<<20))
	var list fixture.Roster
	if err == nil {
		list, err = fixture.ReadOfficialsList(data)
	}
	rosterFills.Inc("list", result(err))
	if err != nil {
		s.logf(ev.ID, "officials list %q: %v", h.Filename, err)
		http.Error(w, h.Filename+": "+err.Error(), http.StatusUnprocessableEntity)
		return
	}
	s.fill(w, r, ev, list, fmt.Sprintf("the list %q (%d officials)", h.Filename, len(list)))
}

func (s *Site) fill(w http.ResponseWriter, r *http.Request, ev *fixture.Event, from fixture.Roster, what string) {
	overwrite := r.FormValue("overwrite") == "1"
	cs := ev.CrewList()
	rep := fixture.Fill(cs, from, overwrite)
	ev.SetCrews(cs)
	s.save(ev)
	s.logf(ev.ID, "crews filled in from %s (overwrite %v): %d officials, %d found, %d changed; not found: %s; name twice on it: %s", what, overwrite,
		rep.Officials, rep.Matched, rep.Changed, strings.Join(rep.NotFound, ", "), strings.Join(rep.Twice, ", "))
	writeJSON(w, CrewsAnswer{Crews: ev.CrewList(), Roles: officialRoles, Report: &rep})
}

func (s *Site) wftdaRoster(id string) (fixture.Roster, error) {
	s.rosterMu.Lock()
	defer s.rosterMu.Unlock()
	if s.roster != nil && time.Since(s.rosterAt) < 6*time.Hour {
		return s.roster, nil
	}
	start := time.Now()
	page, err := s.cfg.Roster()
	if err != nil {
		rosterDownloads.Inc("error")
		return nil, err
	}
	roster, err := fixture.ParseRoster(page)
	rosterDownloads.Inc(result(err))
	if err != nil {
		return nil, err
	}
	s.logf(id, "WFTDA roster downloaded in %s: %d certified officials", time.Since(start).Round(time.Millisecond), len(roster))
	s.roster, s.rosterAt = roster, time.Now()
	return roster, nil
}

// --- keeping tournaments -------------------------------------------------------------

var idRe = regexp.MustCompile(`^[0-9a-f]{10}$`)

func (s *Site) event(id string) *fixture.Event {
	if !idRe.MatchString(id) {
		return nil
	}
	s.mu.Lock()
	ev, gone := s.events[id], s.deleted[id]
	s.mu.Unlock()
	if gone {
		return nil
	}
	if ev == nil && s.cfg.Data != "" {
		data, err := os.ReadFile(filepath.Join(s.cfg.Data, id+".json"))
		if err == nil {
			ev = &fixture.Event{}
			if json.Unmarshal(data, ev) != nil {
				return nil
			}
			s.mu.Lock()
			s.events[id] = ev
			s.mu.Unlock()
			s.linked(ev)
		}
	}
	if ev != nil && time.Since(ev.Loaded) > s.cfg.Keep {
		return nil
	}
	return ev
}

// save keeps a tournament on disk, whole or not at all: it's written to a
// file of its own next to it, and that takes the old one's place only once
// it's all on disk. A crash halfway leaves the one before.
func (s *Site) save(ev *fixture.Event) {
	if s.cfg.Data == "" {
		return
	}
	s.saveMu.Lock() // one at a time: the last change is what stays
	defer s.saveMu.Unlock()
	s.mu.Lock()
	gone := s.deleted[ev.ID]
	s.mu.Unlock()
	if gone {
		return
	}
	if err := s.writeEvent(ev); err != nil {
		saveErrors.Inc()
		s.logf(ev.ID, "keeping it on disk: %v", err)
	}
}

func (s *Site) writeEvent(ev *fixture.Event) error {
	data, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(s.cfg.Data, ev.ID+".*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone once renamed; else what's left of it
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(f.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(s.cfg.Data, ev.ID+".json"))
}

// deleteEvent forgets a tournament for good, for everyone: its page, team
// links and public calendar stop working, and its file and log go.
func (s *Site) deleteEvent(w http.ResponseWriter, r *http.Request, ev *fixture.Event) {
	s.mu.Lock()
	delete(s.events, ev.ID)
	s.deleted[ev.ID] = true
	for token, id := range s.links {
		if id == ev.ID {
			delete(s.links, token)
		}
	}
	s.mu.Unlock()
	if s.cfg.Data != "" {
		s.saveMu.Lock() // after a save that was under way
		err := os.Remove(filepath.Join(s.cfg.Data, ev.ID+".json"))
		s.saveMu.Unlock()
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			s.logf("", "deleting tournament %s: %v", ev.ID, err)
			http.Error(w, "the tournament's file couldn't be removed", http.StatusInternalServerError)
			return
		}
	}
	s.cfg.Logs.Remove(ev.ID)
	deleted.Inc()
	s.logf("", "deleted tournament %s %q", ev.ID, ev.T.Name)
	w.WriteHeader(http.StatusNoContent)
}

// Clean forgets tournaments older than Keep, in memory and on disk.
func (s *Site) Clean() {
	s.mu.Lock()
	for id, ev := range s.events {
		if time.Since(ev.Loaded) > s.cfg.Keep {
			delete(s.events, id)
			s.cfg.Logs.Remove(id)
			if s.cfg.Data == "" {
				expired.Inc() // else counted when its file goes, below
			}
		}
	}
	s.mu.Unlock()
	if s.cfg.Data == "" {
		return
	}
	list, _ := filepath.Glob(filepath.Join(s.cfg.Data, "*.json"))
	for _, f := range list {
		if st, err := os.Stat(f); err == nil && time.Since(st.ModTime()) > s.cfg.Keep {
			if os.Remove(f) == nil {
				expired.Inc()
			}
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
