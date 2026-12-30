package web

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/config"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/fakeslskd"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/jobs"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/slskd"
)

const slskdKey, torznabKey, password = "slskd-secret-key", "torznab-secret-key", "qbit-secret-password"

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *safeBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type lab struct {
	*testing.T
	fake *fakeslskd.Server
	cfg  config.Config
	url  string
	http *http.Client
	logs *safeBuffer
}

func newLab(t *testing.T) *lab {
	down := t.TempDir()
	l := &lab{T: t, fake: fakeslskd.New(slskdKey, down), logs: &safeBuffer{}}
	backend := httptest.NewServer(l.fake)
	l.cfg = config.Config{SlskdURL: backend.URL, SlskdKey: slskdKey, TorznabKey: torznabKey, QbitUser: "bookorbit", QbitPassword: password,
		DataDir: t.TempDir(), DownloadDir: filepath.Join(down, "req"), SlskdSubdir: "req", SearchTime: 5 * time.Second, EmptyTime: time.Second,
		QueueStall: time.Hour, TransferStall: time.Hour, RetryUsers: true, MaxUsers: 3, KeepDays: 14}
	_ = os.Mkdir(l.cfg.DownloadDir, 0o755)
	log := slog.New(slog.NewTextHandler(l.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := slskd.New(l.cfg.SlskdURL, l.cfg.SlskdKey)
	e, err := jobs.New(l.cfg, c, log, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.Run(ctx, 20*time.Millisecond); close(done) }()
	front := httptest.NewServer(New(l.cfg, e, c, log))
	t.Cleanup(func() { front.Close(); cancel(); <-done; backend.Close() })
	jar, _ := cookiejar.New(nil)
	l.url, l.http = front.URL, &http.Client{Jar: jar}
	return l
}

func (l *lab) get(path string) (int, string) {
	l.Helper()
	r, err := l.http.Get(l.url + path)
	if err != nil {
		l.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

func (l *lab) post(path string, v url.Values) (int, string) {
	l.Helper()
	r, err := l.http.PostForm(l.url+path, v)
	if err != nil {
		l.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return r.StatusCode, string(b)
}

// add sends a multipart form, as BookOrbit does.
func (l *lab) add(link string) string {
	l.Helper()
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	_ = w.WriteField("urls", link)
	_ = w.WriteField("category", "books")
	w.Close()
	r, err := l.http.Post(l.url+"/api/v2/torrents/add", w.FormDataContentType(), &b)
	if err != nil {
		l.Fatal(err)
	}
	defer r.Body.Close()
	out, _ := io.ReadAll(r.Body)
	return string(out)
}

type feed struct {
	Items []struct {
		Title string `xml:"title"`
		Attrs []struct {
			Name  string `xml:"name,attr"`
			Value string `xml:"value,attr"`
		} `xml:"attr"`
	} `xml:"channel>item"`
}

func (l *lab) find(q, cat string) feed {
	l.Helper()
	_, body := l.get("/api?t=search&extended=1&limit=50&apikey=" + torznabKey + "&cat=" + cat + "&q=" + url.QueryEscape(q))
	var f feed
	if err := xml.Unmarshal([]byte(body), &f); err != nil {
		l.Fatal(err, body)
	}
	return f
}

func (l *lab) infos(query string) (out []torrent) {
	l.Helper()
	code, body := l.get("/api/v2/torrents/info?" + query)
	if err := json.Unmarshal([]byte(body), &out); err != nil || code != 200 {
		l.Fatal(code, err, body)
	}
	return
}

func TestWholeFlow(t *testing.T) {
	l := newLab(t)
	l.fake.Add(&fakeslskd.User{Name: "ann & co/é", Free: true, Share: map[string][]byte{`B\Frank Herbert - Dune & more.epub`: []byte("data")}})
	f := l.find("Dune Frank Herbert", "7020")
	if len(f.Items) != 1 || f.Items[0].Title != "Frank Herbert - Dune & more [EPUB]" {
		t.Fatalf("%+v", f)
	}
	a := map[string]string{}
	for _, x := range f.Items[0].Attrs {
		a[x.Name] = x.Value
	}
	if a["infohash"] == "" || a["seeders"] == "0" || a["size"] != "4" {
		t.Error(a)
	}
	if l.find("Dune Frank Herbert", "3030").Items != nil {
		t.Error("an ebook was offered as an audiobook")
	}
	if _, b := l.post("/api/v2/auth/login", url.Values{"username": {"bookorbit"}, "password": {password}}); b != "Ok." {
		t.Fatal(b)
	}
	if b := l.add(a["magneturl"]); b != "Ok." {
		t.Fatal(b)
	}
	var got torrent
	for range 200 {
		if got = l.infos("hashes=" + a["infohash"])[0]; got.State == "stoppedUP" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got.State != "stoppedUP" || got.Progress != 1 || got.Category != "books" {
		t.Fatalf("%+v", got)
	}
	if _, err := os.Stat(filepath.Join(got.ContentPath, "Frank Herbert - Dune & more.epub")); err != nil {
		t.Error(err)
	}
	if n := len(l.infos("category=other")) + len(l.infos("sort=hash&limit=1000&offset=1000")) + len(l.infos("hashes="+strings.Repeat("0", 40))); n != 0 {
		t.Error("filters are ignored")
	}
	l.post("/api/v2/torrents/delete", url.Values{"hashes": {a["infohash"]}, "deleteFiles": {"true"}})
	if len(l.infos("")) != 0 {
		t.Error("still listed after deleting")
	}
	for _, s := range []string{slskdKey, torznabKey, password} {
		if strings.Contains(l.logs.String(), s) {
			t.Error("a secret is in the log")
		}
	}
}

func TestLoginsAreRequired(t *testing.T) {
	l := newLab(t)
	for _, p := range []string{"/api?t=caps", "/api?t=search&q=x&apikey=wrong"} {
		if _, b := l.get(p); !strings.Contains(b, `code="100"`) {
			t.Error(p, b)
		}
	}
	for _, p := range []string{"/api/v2/app/version", "/api/v2/torrents/info"} {
		if c, _ := l.get(p); c != 403 {
			t.Error(p, c)
		}
	}
	if c, _ := l.post("/api/v2/torrents/delete", url.Values{"hashes": {"x"}}); c != 403 {
		t.Error(c)
	}
	if _, b := l.post("/api/v2/auth/login", url.Values{"username": {"bookorbit"}, "password": {"wrong"}}); b != "Fails." {
		t.Error(b)
	}
	if c, _ := l.get("/"); c != 401 {
		t.Error("status page is open")
	}
	if strings.Contains(l.logs.String(), "wrong") {
		t.Error("logged a password that was tried")
	}
}

func TestCaps(t *testing.T) {
	l := newLab(t)
	if _, b := l.get("/api?t=caps&apikey=" + torznabKey); !strings.Contains(b, "<caps>") || !strings.Contains(b, `id="7020"`) || !strings.Contains(b, `id="3030"`) {
		t.Error(b)
	}
}

func TestRealTorrentsAreRefused(t *testing.T) {
	l := newLab(t)
	l.post("/api/v2/auth/login", url.Values{"username": {"bookorbit"}, "password": {password}})
	for _, u := range []string{"magnet:?xt=urn:btih:" + strings.Repeat("ab", 20), "http://example.com/x.torrent", "", "magnet:?xt=nope"} {
		if b := l.add(u); b != "Fails." {
			t.Error(u, b)
		}
	}
}

func TestDeleteAllIsRefused(t *testing.T) {
	l := newLab(t)
	l.post("/api/v2/auth/login", url.Values{"username": {"bookorbit"}, "password": {password}})
	if c, _ := l.post("/api/v2/torrents/delete", url.Values{"hashes": {"all"}, "deleteFiles": {"true"}}); c != 400 {
		t.Error(c)
	}
}

func TestOnlyHomeNetwork(t *testing.T) {
	h := localOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	for _, c := range []struct {
		from, header string
		want         int
	}{{"192.168.1.6:1", "", 200}, {"172.17.0.13:1", "", 200}, {"[::1]:1", "", 200}, {"[::ffff:10.0.0.2]:1", "", 200},
		{"8.8.8.8:1", "", 403}, {"[2001:4860::8888]:1", "", 403}, {"172.17.0.4:1", "X-Forwarded-For", 403}, {"172.17.0.4:1", "CF-Connecting-IP", 403}} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.from
		if c.header != "" {
			r.Header.Set(c.header, "1.2.3.4")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Error(c, w.Code)
		}
	}
}

func TestSearchTiming(t *testing.T) {
	l := newLab(t)
	l.fake.Slow = time.Minute
	start := time.Now()
	if l.find("Nothing Here", "7020").Items != nil || time.Since(start) > 3*time.Second {
		t.Error("an empty search should stop early:", time.Since(start))
	}
	l.fake.Add(&fakeslskd.User{Name: "ann", Free: true, Share: map[string][]byte{`B\Dune.epub`: []byte("data")}})
	start = time.Now()
	if len(l.find("Dune", "7020").Items) != 1 || time.Since(start) > 6*time.Second {
		t.Error("a slow search should be cut off with its results:", time.Since(start))
	}
}

func TestFollowUpSearchSharesTheClock(t *testing.T) {
	s := &Server{cfg: config.Config{SearchTime: 15 * time.Second}}
	t0 := time.Now()
	if d := s.deadline("Dune Frank Herbert", t0).Sub(t0); d != 15*time.Second {
		t.Error(d)
	}
	t1 := t0.Add(8 * time.Second)
	if d := s.deadline("Dune", t1).Sub(t1); d != 10*time.Second {
		t.Error(d)
	}
	if d := s.deadline("Emma", t1).Sub(t1); d != 15*time.Second {
		t.Error("an unrelated search was shortened:", d)
	}
}

func TestSlskdTroubleIsReported(t *testing.T) {
	l := newLab(t)
	l.fake.Down = true
	if _, b := l.get("/api?t=search&q=dune&apikey=" + torznabKey); !strings.Contains(b, "<error") || strings.Contains(b, slskdKey) {
		t.Error(b)
	}
	l.fake.Do(func() { l.fake.Down = false; l.fake.Busy = 2 })
	l.fake.Add(&fakeslskd.User{Name: "ann", Share: map[string][]byte{`B\Dune.epub`: []byte("data")}})
	if len(l.find("Dune", "").Items) != 1 {
		t.Error("a busy slskd should be asked again")
	}
}

func TestStatusPageEscapesNames(t *testing.T) {
	l := newLab(t)
	l.fake.Add(&fakeslskd.User{Name: "<script>alert(1)</script>", Free: true, Hold: true, Share: map[string][]byte{`B\Dune <b>.epub`: []byte("data")}})
	f := l.find("Dune", "7020")
	l.post("/api/v2/auth/login", url.Values{"username": {"bookorbit"}, "password": {password}})
	for _, a := range f.Items[0].Attrs {
		if a.Name == "magneturl" {
			l.add(a.Value)
		}
	}
	time.Sleep(200 * time.Millisecond)
	r, _ := http.NewRequest("GET", l.url+"/", nil)
	r.SetBasicAuth("bookorbit", password)
	res, err := l.http.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 || !strings.Contains(string(b), "Dune") || strings.Contains(string(b), "<script>") {
		t.Error(res.StatusCode, string(b))
	}
}
