// Package fakeslskd imitates the slskd 0.26 calls the bridge uses, for tests only.
package fakeslskd

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type User struct {
	Name    string
	Share   map[string][]byte // full Soulseek path -> contents
	Hidden  map[string]bool   // shared, but left out of search results
	Offline bool
	Hold    bool           // keep downloads queued remotely
	Freeze  bool           // start sending, then go silent
	Fail    map[string]int // path -> how many more times it fails (-1: always)
	Free    bool
	Queue   int64
	Speed   int
}

type transfer struct {
	ID               string `json:"id"`
	Username         string `json:"username"`
	Filename         string `json:"filename"`
	Size             int64  `json:"size"`
	State            string `json:"state"`
	BytesTransferred int64  `json:"bytesTransferred"`
	Exception        string `json:"exception,omitempty"`
	dest             string
	Removed          bool `json:"removed"`
}

type search struct {
	text    string
	started time.Time
	stopped bool
	ended   time.Time
}

type Server struct {
	mu        sync.Mutex
	Key       string
	Downloads string // slskd's own downloads folder
	Users     map[string]*User
	Searches  []string
	Slow      time.Duration // how long a search runs
	Down      bool
	Posts     int
	LoseFiles bool // report success without writing files
	Busy      int  // answer 429 this many times
	batches   map[string][]*transfer
	searches  map[string]*search
	n         int
}

func New(key, downloads string) *Server {
	return &Server{Key: key, Downloads: downloads, Users: map[string]*User{}, batches: map[string][]*transfer{}, searches: map[string]*search{}}
}

// Do changes the fake safely while it is being used.
func (s *Server) Do(f func()) { s.mu.Lock(); defer s.mu.Unlock(); f() }

func (s *Server) Add(u *User) *User { s.Do(func() { s.Users[u.Name] = u }); return u }

// Transfers returns "user state" for every transfer.
func (s *Server) Transfers() (out []string) {
	s.Do(func() {
		for _, b := range s.batches {
			for _, t := range b {
				out = append(out, t.Username+" "+t.State)
			}
		}
	})
	return
}

func (s *Server) advance() {
	for _, b := range s.batches {
		for _, t := range b {
			u := s.Users[t.Username]
			if strings.HasPrefix(t.State, "Completed") || u.Hold {
				continue
			}
			if n := u.Fail[t.Filename]; n != 0 {
				if n > 0 {
					u.Fail[t.Filename]--
				}
				t.State, t.Exception = "Completed, Errored", "Transfer failed: remote file error"
				continue
			}
			if t.State != "InProgress" {
				t.State, t.BytesTransferred = "InProgress", t.Size/2
				continue
			}
			if u.Freeze {
				continue
			}
			t.State, t.BytesTransferred = "Completed, Succeeded", t.Size
			if !s.LoseFiles {
				dir := filepath.Join(s.Downloads, t.dest)
				_ = os.MkdirAll(dir, 0o755)
				_ = os.WriteFile(filepath.Join(dir, base(t.Filename)), u.Share[t.Filename], 0o644)
			}
		}
	}
}

func base(p string) string { return p[strings.LastIndexAny(p, `\/`)+1:] }
func dir(p string) string  { return p[:max(strings.LastIndexAny(p, `\/`), 0)] }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(code int, msg string) { http.Error(w, msg, code) }
	out := func(v any) { w.Header().Set("Content-Type", "application/json"); _ = json.NewEncoder(w).Encode(v) }
	if s.Down {
		panic(http.ErrAbortHandler)
	}
	if r.Header.Get("X-API-Key") != s.Key {
		fail(401, "")
		return
	}
	p := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v0/"), "/")
	if s.Busy > 0 && r.Method == "POST" {
		s.Busy--
		fail(429, "busy")
		return
	}
	switch {
	case p[0] == "application":
		out(map[string]any{"version": map[string]string{"current": "0.26.2"}})
	case p[0] == "searches" && r.Method == "POST":
		var in struct{ ID, SearchText string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		s.Searches = append(s.Searches, in.SearchText)
		s.searches[in.ID] = &search{text: in.SearchText, started: time.Now()}
		out(map[string]string{"id": in.ID})
	case p[0] == "searches":
		q := s.searches[p[1]]
		if q == nil {
			fail(404, "")
			return
		}
		files := 0
		res := s.results(q.text)
		for _, x := range res {
			files += len(x["files"].([]map[string]any))
		}
		if q.ended.IsZero() && (q.stopped || time.Since(q.started) >= s.Slow) {
			q.ended = time.Now()
		}
		switch {
		case r.Method == "PUT":
			q.stopped = true
		case r.Method == "DELETE":
			delete(s.searches, p[1])
			w.WriteHeader(204)
		case len(p) == 3:
			if q.ended.IsZero() {
				res = []map[string]any{}
			}
			out(res)
		default:
			// Like the real one: "Completed" shows up before the results are saved.
			v := map[string]any{"id": p[1], "state": "Completed, TimedOut", "fileCount": files}
			if time.Since(q.ended) > 200*time.Millisecond && !q.ended.IsZero() {
				v["endedAt"] = q.ended
			}
			out(v)
		}
	case p[0] == "users" && len(p) == 3 && p[2] == "directory":
		u := s.Users[p[1]]
		if u == nil || u.Offline {
			fail(404, "offline")
			return
		}
		var in struct{ Directory string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		files := []map[string]any{}
		for name, b := range u.Share {
			if dir(name) == in.Directory {
				files = append(files, map[string]any{"filename": base(name), "size": len(b)})
			}
		}
		out([]map[string]any{{"name": in.Directory, "files": files}})
	case strings.HasPrefix(r.URL.Path, "/api/v0/transfers/downloads/batches"):
		if r.Method == "POST" {
			s.enqueue(w, r)
			return
		}
		b, ok := s.batches[p[3]]
		if !ok {
			fail(404, "")
			return
		}
		s.advance()
		out(map[string]any{"id": p[3], "transfers": b})
	case strings.HasPrefix(r.URL.Path, "/api/v0/transfers/downloads/") && r.Method == "DELETE":
		for _, b := range s.batches {
			for _, t := range b {
				if t.ID == p[3] {
					if !strings.HasPrefix(t.State, "Completed") {
						t.State, t.Exception = "Completed, Cancelled", "Cancelled"
					}
					t.Removed = t.Removed || r.URL.Query().Get("remove") == "true"
				}
			}
		}
		w.WriteHeader(204)
	default:
		fail(500, "the fake has no "+r.Method+" "+r.URL.Path)
	}
}

func (s *Server) enqueue(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID, Username string
		Files        []struct {
			Filename string
			Size     int64
		}
		Options struct{ Destination string }
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	s.Posts++
	u := s.Users[in.Username]
	if u == nil || u.Offline {
		http.Error(w, "offline", 404)
		return
	}
	if _, dup := s.batches[in.ID]; dup {
		http.Error(w, "exists", 409)
		return
	}
	if d := in.Options.Destination; d == "" || filepath.IsAbs(d) || strings.Contains(d, "..") {
		http.Error(w, "bad destination", 400)
		return
	}
	s.batches[in.ID] = []*transfer{}
	for _, f := range in.Files {
		s.n++
		s.batches[in.ID] = append(s.batches[in.ID], &transfer{ID: in.ID[:24] + leftPad(s.n), Username: u.Name, Filename: f.Filename, Size: f.Size, State: "Queued, Remotely", dest: in.Options.Destination})
	}
	w.WriteHeader(201)
	_, _ = w.Write([]byte(`{}`))
}

func leftPad(n int) string {
	s := "000000000000"
	for i := len(s) - 1; n > 0; i-- {
		s = s[:i] + string(rune('0'+n%10)) + s[i+1:]
		n /= 10
	}
	return s
}

func (s *Server) results(text string) []map[string]any {
	out := []map[string]any{}
	for _, u := range s.Users {
		files := []map[string]any{}
		for name, b := range u.Share {
			hit := !u.Hidden[name]
			for _, w := range strings.Fields(strings.ToLower(text)) {
				hit = hit && strings.Contains(strings.ToLower(name), w)
			}
			if hit {
				files = append(files, map[string]any{"filename": name, "size": len(b)})
			}
		}
		if len(files) > 0 {
			out = append(out, map[string]any{"username": u.Name, "hasFreeUploadSlot": u.Free, "queueLength": u.Queue, "uploadSpeed": u.Speed, "files": files})
		}
	}
	return out
}
