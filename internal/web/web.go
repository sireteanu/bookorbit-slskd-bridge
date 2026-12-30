// Package web serves the two APIs BookOrbit talks to, plus a small status page.
package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/books"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/config"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/jobs"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/slskd"
)

type Searcher interface {
	Search(ctx context.Context, text string, empty time.Duration, deadline time.Time) ([]slskd.Response, error)
}

type Server struct {
	cfg    config.Config
	engine *jobs.Engine
	search Searcher
	log    *slog.Logger

	mu       sync.Mutex
	sessions map[string]time.Time
	recent   []recentSearch
}

type recentSearch struct {
	text  string
	start time.Time
}

const (
	sessionLife = time.Hour
	// BookOrbit gives one indexer 20 seconds for all its spellings of a query together.
	clientLimit = 18 * time.Second
	maxBody     = 1 << 20
)

func New(cfg config.Config, e *jobs.Engine, s Searcher, log *slog.Logger) http.Handler {
	w := &Server{cfg: cfg, engine: e, search: s, log: log, sessions: map[string]time.Time{}}
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(rw http.ResponseWriter, _ *http.Request) { io.WriteString(rw, "ok\n") })
	m.HandleFunc("GET /api", w.torznab)
	m.HandleFunc("POST /api/v2/auth/login", w.login)
	m.HandleFunc("GET /api/v2/app/version", w.session(func(rw http.ResponseWriter, _ *http.Request) { io.WriteString(rw, "v5.0.0") }))
	m.HandleFunc("GET /api/v2/torrents/info", w.session(w.info))
	m.HandleFunc("POST /api/v2/torrents/add", w.session(w.add))
	m.HandleFunc("POST /api/v2/torrents/delete", w.session(w.remove))
	m.HandleFunc("GET /{$}", w.status)
	return localOnly(m)
}

// localOnly refuses internet addresses and anything that came through a reverse proxy, so the
// bridge stays private even if someone points a proxy at it by mistake.
func localOnly(next http.Handler) http.Handler {
	cgnat := netip.MustParsePrefix("100.64.0.0/10")
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		ap, err := netip.ParseAddrPort(r.RemoteAddr)
		ip := ap.Addr().Unmap()
		local := err == nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || cgnat.Contains(ip))
		proxied := r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != "" || r.Header.Get("CF-Connecting-IP") != ""
		if !local || proxied {
			http.Error(rw, "this service only answers on the home network", http.StatusForbidden)
			return
		}
		r.Body = http.MaxBytesReader(rw, r.Body, maxBody)
		next.ServeHTTP(rw, r)
	})
}

func same(a, b string) bool {
	x, y := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(x[:], y[:]) == 1
}

// ---- Torznab ----

type attr struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}
type enclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}
type item struct {
	Title    string    `xml:"title"`
	GUID     string    `xml:"guid"`
	Size     int64     `xml:"size"`
	Category int       `xml:"category"`
	Attrs    []attr    `xml:"torznab:attr"`
	Encl     enclosure `xml:"enclosure"`
}
type rss struct {
	XMLName xml.Name `xml:"rss"`
	Version string   `xml:"version,attr"`
	NS      string   `xml:"xmlns:torznab,attr"`
	Title   string   `xml:"channel>title"`
	Items   []item   `xml:"channel>item"`
}

const caps = `<caps><server title="bookorbit-slskd-bridge"/><limits max="100" default="50"/>` +
	`<searching><search available="yes" supportedParams="q"/><book-search available="yes" supportedParams="q,title,author"/></searching>` +
	`<categories><category id="3000" name="Audio"><subcat id="3030" name="Audiobook"/></category>` +
	`<category id="7000" name="Books"><subcat id="7020" name="EBook"/></category></categories></caps>`

func xmlOut(rw http.ResponseWriter, body string) {
	rw.Header().Set("Content-Type", "application/xml; charset=utf-8")
	io.WriteString(rw, xml.Header+body)
}

func xmlError(rw http.ResponseWriter, code int, text string) {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(text))
	xmlOut(rw, fmt.Sprintf(`<error code="%d" description="%s"/>`, code, b.String()))
}

func (s *Server) torznab(rw http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !same(q.Get("apikey"), s.cfg.TorznabKey) {
		time.Sleep(500 * time.Millisecond)
		xmlError(rw, 100, "Incorrect API key")
		return
	}
	switch q.Get("t") {
	case "caps":
		xmlOut(rw, caps)
	case "search", "book":
		s.searchBooks(rw, r, q)
	default:
		xmlError(rw, 202, "No such function")
	}
}

func (s *Server) searchBooks(rw http.ResponseWriter, r *http.Request, q url.Values) {
	kind, ok := kindOf(q.Get("cat"))
	text := strings.TrimSpace(q.Get("q"))
	if text == "" {
		text = strings.TrimSpace(q.Get("title") + " " + q.Get("author"))
	}
	limit, err := strconv.Atoi(q.Get("limit"))
	if err != nil || limit < 1 || limit > 100 {
		limit = 50
	}
	var offers []books.Offer
	if clean := books.SearchText(text); clean != "" && ok {
		start := time.Now()
		responses, err := s.search.Search(r.Context(), clean, s.cfg.EmptyTime, s.deadline(clean, start))
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			s.log.Warn("search failed", "query", clean, "error", err)
			xmlError(rw, 900, "slskd search failed: "+err.Error())
			return
		}
		offers = books.Build(text, kind, responses, time.Now())
		offers = offers[:min(len(offers), limit)]
		s.engine.Remember(offers)
		s.log.Info("search", "query", clean, "kind", kind, "users", len(responses), "results", len(offers), "took", time.Since(start).Round(100*time.Millisecond))
	}
	out := rss{Version: "2.0", NS: "http://torznab.com/schemas/2015/feed", Title: "bookorbit-slskd-bridge", Items: []item{}}
	for _, o := range offers {
		cat := 7020
		if o.Kind == books.Audiobook {
			cat = 3030
		}
		magnet := "magnet:?xt=urn:btih:" + o.Hash + "&dn=" + url.QueryEscape(o.Title)
		out.Items = append(out.Items, item{Title: o.Title, GUID: "slskd-" + o.Hash, Size: o.Size, Category: cat,
			Encl: enclosure{magnet, o.Size, "application/x-bittorrent"},
			Attrs: []attr{{"category", strconv.Itoa(cat)}, {"size", strconv.FormatInt(o.Size, 10)}, {"infohash", o.Hash}, {"magneturl", magnet},
				{"seeders", strconv.Itoa(o.Sources[0].Availability())}}})
		// The file count is left out on purpose: BookOrbit takes more than 12 files for several books,
		// while here a folder of tracks is one audiobook.
	}
	b, err := xml.Marshal(out)
	if err != nil {
		xmlError(rw, 900, "could not build the answer")
		return
	}
	xmlOut(rw, string(b))
}

// deadline limits a search. BookOrbit repeats an empty search with only the title and without
// starting its clock again, so such a follow-up gets just the time that is left.
func (s *Server) deadline(text string, now time.Time) time.Time {
	d := now.Add(s.cfg.SearchTime)
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := s.recent[:0]
	for _, p := range s.recent {
		if now.Sub(p.start) < clientLimit {
			keep = append(keep, p)
			if p.text != text && strings.HasPrefix(p.text, text) && p.start.Add(clientLimit).Before(d) {
				d = p.start.Add(clientLimit)
			}
		}
	}
	s.recent = append(keep, recentSearch{text, now})
	if floor := now.Add(5 * time.Second); d.Before(floor) {
		d = floor
	}
	return d
}

// kindOf reads Torznab categories. No category means everything.
func kindOf(cat string) (kind string, ok bool) {
	e, a := false, false
	for _, c := range strings.Split(cat, ",") {
		switch c = strings.TrimSpace(c); c {
		case "":
		case "7000", "7020":
			e = true
		case "3000", "3030":
			a = true
		}
	}
	switch {
	case (e && a) || strings.Trim(cat, ", ") == "":
		return "", true
	case e:
		return books.Ebook, true
	case a:
		return books.Audiobook, true
	}
	return "", false
}

// ---- qBittorrent ----

func (s *Server) login(rw http.ResponseWriter, r *http.Request) {
	if !same(r.PostFormValue("username"), s.cfg.QbitUser) || !same(r.PostFormValue("password"), s.cfg.QbitPassword) {
		time.Sleep(time.Second)
		s.log.Warn("login refused", "from", r.RemoteAddr)
		io.WriteString(rw, "Fails.")
		return
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	sid := hex.EncodeToString(b)
	s.mu.Lock()
	for k, t := range s.sessions {
		if time.Since(t) > sessionLife {
			delete(s.sessions, k)
		}
	}
	s.sessions[sid] = time.Now()
	s.mu.Unlock()
	http.SetCookie(rw, &http.Cookie{Name: "SID", Value: sid, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
	io.WriteString(rw, "Ok.")
}

func (s *Server) session(next http.HandlerFunc) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("SID")
		ok := false
		if err == nil {
			s.mu.Lock()
			if t, found := s.sessions[c.Value]; found && time.Since(t) < sessionLife {
				s.sessions[c.Value], ok = time.Now(), true
			}
			s.mu.Unlock()
		}
		if !ok {
			http.Error(rw, "Forbidden", http.StatusForbidden)
			return
		}
		next(rw, r)
	}
}

type torrent struct {
	Hash        string  `json:"hash"`
	Name        string  `json:"name"`
	State       string  `json:"state"`
	Progress    float64 `json:"progress"`
	Downloaded  int64   `json:"downloaded"`
	Size        int64   `json:"size"`
	TotalSize   int64   `json:"total_size"`
	SavePath    string  `json:"save_path"`
	ContentPath string  `json:"content_path"`
	Category    string  `json:"category"`
	AddedOn     int64   `json:"added_on"`
	Ratio       float64 `json:"ratio"`
	RatioLimit  int     `json:"ratio_limit"`
	SeedLimit   int     `json:"seeding_time_limit"`
}

var states = map[jobs.State]string{jobs.Queued: "queuedDL", jobs.Downloading: "downloading", jobs.Completed: "stoppedUP", jobs.Failed: "error"}

func (s *Server) info(rw http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	want := map[string]bool{}
	for _, h := range strings.Split(strings.ToLower(q.Get("hashes")), "|") {
		if h != "" {
			want[h] = true
		}
	}
	out := []torrent{}
	for _, v := range s.engine.List() {
		if (len(want) > 0 && !want[v.Hash]) || (q.Has("category") && q.Get("category") != v.Category) {
			continue
		}
		t := torrent{Hash: v.Hash, Name: v.Title, State: states[v.State], Downloaded: v.Bytes, Size: v.Size, TotalSize: v.Size,
			SavePath: s.cfg.DownloadDir, ContentPath: v.ContentPath, Category: v.Category, AddedOn: v.Added.Unix(), RatioLimit: -2, SeedLimit: -2}
		if v.State == jobs.Completed {
			t.Progress = 1
		} else if v.Size > 0 {
			t.Progress = min(float64(v.Bytes)/float64(v.Size), 0.99) // 100% only once the files are in place
		}
		out = append(out, t)
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	out = out[min(max(offset, 0), len(out)):]
	if limit, _ := strconv.Atoi(q.Get("limit")); limit > 0 {
		out = out[:min(limit, len(out))]
	}
	rw.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(rw).Encode(out)
}

var btih = regexp.MustCompile(`(?i)^urn:btih:([0-9a-f]{40})$`)

func (s *Server) add(rw http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(maxBody); err != nil && err != http.ErrNotMultipart {
		http.Error(rw, "bad form", http.StatusBadRequest)
		return
	}
	u, err := url.Parse(strings.TrimSpace(r.FormValue("urls")))
	if err == nil && u.Scheme == "magnet" {
		if m := btih.FindStringSubmatch(u.Query().Get("xt")); m != nil {
			if err = s.engine.Add(strings.ToLower(m[1]), r.FormValue("category")); err == nil {
				io.WriteString(rw, "Ok.")
				return
			}
			s.log.Warn("add refused", "error", err)
		}
	} else {
		s.log.Warn("add refused: only this bridge's own Soulseek links are accepted, not real torrents")
	}
	io.WriteString(rw, "Fails.")
}

func (s *Server) remove(rw http.ResponseWriter, r *http.Request) {
	files := r.PostFormValue("deleteFiles") == "true"
	hashes := r.PostFormValue("hashes")
	if hashes == "all" { // qBittorrent allows this; nothing here should ever clear everything at once
		http.Error(rw, "name each hash", http.StatusBadRequest)
		return
	}
	for _, h := range strings.Split(strings.ToLower(hashes), "|") {
		if err := s.engine.Remove(h, files); err != nil {
			http.Error(rw, "could not save", http.StatusInternalServerError)
			return
		}
	}
}

// ---- status page ----

var page = template.Must(template.New("status").Funcs(template.FuncMap{
	"mb":   func(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/(1<<20)) },
	"when": func(t time.Time) string { return t.Format("2 Jan 15:04") },
}).Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>Soulseek bridge</title>
<style>body{font:15px system-ui;margin:1.5rem;max-width:60rem}li{margin:.8rem 0;list-style:none}ul{padding:0}.failed{color:#b00020}small{color:#666}@media(prefers-color-scheme:dark){body{background:#151515;color:#ddd}.failed{color:#ff8a80}small{color:#999}}</style>
<h1>Soulseek bridge</h1>{{if not .}}<p>No downloads yet.</p>{{end}}<ul>{{range .}}<li><b>{{.Title}}</b><br><span class="{{.State}}">{{.State}}</span>, {{mb .Bytes}} of {{mb .Size}}
{{if .User}}<br><small>from {{.User}}, user {{.Tries}}, added {{when .Added}}</small>{{end}}{{if .Reason}}<br><span class="failed">{{.Reason}}</span>{{end}}</li>{{end}}</ul></html>`))

func (s *Server) status(rw http.ResponseWriter, r *http.Request) {
	u, p, _ := r.BasicAuth()
	if !same(u, s.cfg.QbitUser) || !same(p, s.cfg.QbitPassword) {
		if u != "" {
			time.Sleep(time.Second)
		}
		rw.Header().Set("WWW-Authenticate", `Basic realm="Soulseek bridge"`)
		http.Error(rw, "login needed", http.StatusUnauthorized)
		return
	}
	list := s.engine.List()
	sort.Slice(list, func(i, j int) bool { return list[i].Added.After(list[j].Added) })
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	rw.Header().Set("Cache-Control", "no-store")
	_ = page.Execute(rw, list)
}
