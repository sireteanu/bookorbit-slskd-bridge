package jobs

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/books"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/config"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/fakeslskd"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/slskd"
)

type lab struct {
	t      *testing.T
	cfg    config.Config
	fake   *fakeslskd.Server
	client *slskd.Client
	e      *Engine
	mu     sync.Mutex
	clock  time.Time
}

func (l *lab) now() time.Time          { l.mu.Lock(); defer l.mu.Unlock(); return l.clock }
func (l *lab) forward(d time.Duration) { l.mu.Lock(); l.clock = l.clock.Add(d); l.mu.Unlock() }

func newLab(t *testing.T) *lab {
	down := t.TempDir() // slskd's downloads folder; the bridge sees one folder inside it
	l := &lab{t: t, clock: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC), fake: fakeslskd.New("key", down)}
	l.cfg = config.Config{DataDir: t.TempDir(), DownloadDir: filepath.Join(down, "req"), SlskdSubdir: "req",
		QueueStall: 4 * time.Hour, TransferStall: 15 * time.Minute, RetryUsers: true, MaxUsers: 3, KeepDays: 14}
	if err := os.Mkdir(l.cfg.DownloadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(l.fake)
	t.Cleanup(srv.Close)
	l.client = slskd.New(srv.URL, "key")
	l.restart()
	return l
}

func (l *lab) restart() {
	e, err := New(l.cfg, l.client, slog.New(slog.NewTextHandler(io.Discard, nil)), l.now)
	if err != nil {
		l.t.Fatal(err)
	}
	l.e = e
}

func (l *lab) ticks(n int) {
	for range n {
		l.e.tick(context.Background())
		l.e.wg.Wait()
		l.forward(5 * time.Second)
	}
}

func (l *lab) user(name string, free bool, files ...string) *fakeslskd.User {
	u := &fakeslskd.User{Name: name, Free: free, Speed: 1 << 20, Share: map[string][]byte{}, Hidden: map[string]bool{}, Fail: map[string]int{}}
	for _, f := range files {
		u.Share[f] = []byte(strings.Repeat("x", 100+len(filepath.Base(strings.ReplaceAll(f, `\`, "/")))))
	}
	return l.fake.Add(u)
}

func (l *lab) add(q string) string {
	l.t.Helper()
	rs, err := l.client.Search(context.Background(), books.SearchText(q), time.Second, time.Now().Add(6*time.Second))
	if err != nil {
		l.t.Fatal(err)
	}
	o := books.Build(q, "", rs, l.now())
	if len(o) == 0 {
		l.t.Fatal("no results")
	}
	l.e.Remember(o)
	if err := l.e.Add(o[0].Hash, "books"); err != nil {
		l.t.Fatal(err)
	}
	return o[0].Hash
}

func (l *lab) view() View {
	l.t.Helper()
	v := l.e.List()
	if len(v) != 1 {
		l.t.Fatalf("want one job, have %d", len(v))
	}
	return v[0]
}

func (l *lab) want(s State) View {
	l.t.Helper()
	v := l.view()
	if v.State != s {
		l.t.Fatalf("state %s (%s), want %s; %v", v.State, v.Reason, s, l.fake.Transfers())
	}
	return v
}

func (l *lab) files() (out []string) {
	_ = filepath.WalkDir(l.cfg.DownloadDir, func(p string, d os.DirEntry, err error) error {
		if p != l.cfg.DownloadDir {
			r, _ := filepath.Rel(l.cfg.DownloadDir, p)
			out = append(out, r)
		}
		return nil
	})
	return
}

const dune = `B\Frank Herbert - Dune.epub`

func TestEbook(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune)
	l.add("Dune Frank Herbert")
	if v := l.want(Queued); !strings.HasPrefix(v.ContentPath, l.cfg.DownloadDir+"/") {
		t.Error("a queued job needs a location too:", v.ContentPath)
	}
	l.ticks(6)
	v := l.want(Completed)
	if _, err := os.Stat(filepath.Join(v.ContentPath, "Frank Herbert - Dune.epub")); err != nil || v.Bytes != v.Size {
		t.Error(err, v)
	}
}

func TestAudiobookGetsWholeFolder(t *testing.T) {
	l := newLab(t)
	d := `A\Bram Stoker - Dracula\`
	u := l.user("ann", true, d+`CD1\01.mp3`, d+`CD1\02.mp3`, d+`CD2\01.mp3`, d+`CD2\cover.jpg`, d+`CD2\notes.exe`)
	u.Hidden[d+`CD1\02.mp3`] = true // the search result was cut short
	l.add("Dracula Bram Stoker")
	l.ticks(8)
	v := l.want(Completed)
	for _, f := range []string{"CD1/01.mp3", "CD1/02.mp3", "CD2/01.mp3", "CD2/cover.jpg"} {
		if _, err := os.Stat(filepath.Join(v.ContentPath, f)); err != nil {
			t.Error(err)
		}
	}
	if strings.Contains(strings.Join(l.files(), " "), "exe") {
		t.Error("downloaded something that is not part of a book")
	}
}

func TestMissingCoverDoesNotFailBook(t *testing.T) {
	l := newLab(t)
	d := `A\Bram Stoker - Dracula\`
	u := l.user("ann", true, d+`01.mp3`, d+`02.mp3`, d+`cover.jpg`)
	u.Fail[d+`cover.jpg`] = -1
	l.add("Dracula Bram Stoker")
	l.ticks(8)
	l.want(Completed)
}

func TestRetriesThenNextUser(t *testing.T) {
	l := newLab(t)
	a := l.user("ann", true, dune)
	a.Fail[dune] = 1
	l.add("Dune Frank Herbert")
	l.ticks(30)
	if v := l.want(Completed); v.User != "ann" {
		t.Error("one failed file should be retried with the same user")
	}

	l = newLab(t)
	l.user("ann", true, dune).Fail[dune] = -1
	l.user("bob", false, dune)
	l.add("Dune Frank Herbert")
	l.ticks(80)
	if v := l.want(Completed); v.User != "bob" || v.Tries != 2 {
		t.Error(v)
	}
}

func TestOfflineUserIsSkipped(t *testing.T) {
	l := newLab(t)
	a := l.user("ann", true, dune)
	l.user("bob", false, dune)
	l.add("Dune Frank Herbert")
	l.fake.Do(func() { a.Offline = true })
	l.ticks(8)
	if v := l.want(Completed); v.User != "bob" {
		t.Error(v.User)
	}
}

func TestFailureIsReported(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune).Fail[dune] = -1
	h := l.add("Dune Frank Herbert")
	l.ticks(80)
	if v := l.want(Failed); !strings.Contains(v.Reason, "remote file error") {
		t.Error(v.Reason)
	}
	// Grabbing it again starts over.
	if err := l.e.Add(h, "books"); err != nil {
		t.Fatal(err)
	}
	l.want(Queued)
}

func TestNoOtherUserWhenTurnedOff(t *testing.T) {
	l := newLab(t)
	l.cfg.RetryUsers = false
	l.restart()
	l.user("ann", true, dune).Fail[dune] = -1
	l.user("bob", false, dune)
	l.add("Dune Frank Herbert")
	l.ticks(80)
	if v := l.want(Failed); v.Tries != 1 {
		t.Error(v)
	}
}

func TestLongQueueAlsoAsksSecondUser(t *testing.T) {
	l := newLab(t)
	a := l.user("ann", true, dune)
	b := l.user("bob", false, dune)
	a.Hold, b.Hold = true, true
	h := l.add("Dune Frank Herbert")
	l.ticks(5)
	if v := l.want(Queued); v.Tries != 1 || v.Bytes != 0 {
		t.Fatal(v)
	}
	l.forward(4*time.Hour + time.Minute)
	l.ticks(4)
	if v := l.want(Queued); v.Tries != 2 {
		t.Fatal(v)
	}
	if s := strings.Join(l.fake.Transfers(), ","); strings.Contains(s, "Completed") {
		t.Fatal("the first user's place in the queue was given up:", s)
	}
	// BookOrbit gave up and grabs the same result again: the same job goes on.
	posts := l.fake.Posts
	if err := l.e.Add(h, "books"); err != nil {
		t.Fatal(err)
	}
	l.fake.Do(func() { b.Hold = false })
	l.ticks(12)
	if v := l.want(Completed); v.User != "bob" || l.fake.Posts != posts {
		t.Error(v, l.fake.Posts, posts)
	}
	if s := strings.Join(l.fake.Transfers(), ","); !strings.Contains(s, "ann Completed, Cancelled") {
		t.Error("the slower user was not cancelled:", s)
	}
}

func TestSilentTransferMovesOn(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune).Freeze = true
	l.user("bob", false, dune)
	l.add("Dune Frank Herbert")
	l.ticks(5)
	l.want(Downloading)
	for range 8 {
		l.forward(16 * time.Minute)
		l.ticks(5)
	}
	if v := l.want(Completed); v.User != "bob" {
		t.Error(v)
	}
}

func TestSurvivesRestart(t *testing.T) {
	l := newLab(t)
	a := l.user("ann", true, dune)
	a.Hold = true
	l.add("Dune Frank Herbert")
	l.ticks(4)
	l.restart()
	l.fake.Do(func() { a.Hold = false })
	l.ticks(6)
	l.want(Completed)
	if l.fake.Posts != 1 {
		t.Errorf("asked slskd %d times", l.fake.Posts)
	}
	l.restart()
	l.want(Completed)
}

// The bridge stopped after slskd got the request but before that was written down.
func TestRestartInTheMiddleOfAsking(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune).Hold = true
	h := l.add("Dune Frank Herbert")
	l.ticks(3)
	l.e.jobs[h].Attempts[0].Batches[0].Posted = false
	_ = l.e.update(func() {})
	l.restart()
	l.ticks(3)
	if n := len(l.fake.Transfers()); n != 1 {
		t.Errorf("%d transfers, want 1", n)
	}
	l.want(Queued)
}

func TestSlskdDownIsNotAFailure(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune)
	l.add("Dune Frank Herbert")
	l.fake.Do(func() { l.fake.Down = true })
	l.forward(6 * time.Hour)
	l.ticks(20)
	if v := l.want(Queued); v.Tries > 1 {
		t.Error(v)
	}
	l.fake.Do(func() { l.fake.Down = false })
	l.ticks(6)
	l.want(Completed)
}

func TestWrongFolderIsExplained(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune)
	l.fake.LoseFiles = true
	l.add("Dune Frank Herbert")
	l.ticks(6)
	if l.view().State == Completed {
		t.Fatal("finished without files")
	}
	l.forward(4 * time.Minute)
	l.ticks(3)
	if v := l.want(Failed); !strings.Contains(v.Reason, "same folder on the server") {
		t.Error(v.Reason)
	}
}

func TestDeleteOnlyOwnFiles(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune)
	outside := filepath.Join(l.cfg.DownloadDir, "mine.epub")
	_ = os.WriteFile(outside, []byte("x"), 0o644)
	h := l.add("Dune Frank Herbert")
	l.ticks(6)
	v := l.want(Completed)
	extra := filepath.Join(v.ContentPath, "added by hand.txt")
	_ = os.WriteFile(extra, []byte("x"), 0o644)
	if err := l.e.Remove(h, true); err != nil {
		t.Fatal(err)
	}
	l.ticks(3)
	if len(l.e.List()) != 0 || len(l.e.graves) != 0 {
		t.Error("job still there")
	}
	for _, p := range []string{outside, extra} {
		if _, err := os.Stat(p); err != nil {
			t.Error("deleted a file the bridge did not download:", p)
		}
	}
	if _, err := os.Stat(filepath.Join(v.ContentPath, "Frank Herbert - Dune.epub")); err == nil {
		t.Error("the download is still there")
	}
}

// Somebody replaced the file under the same name, so it is no longer the bridge's.
func TestDeleteLeavesReplacedFile(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune)
	h := l.add("Dune Frank Herbert")
	l.ticks(6)
	p := filepath.Join(l.want(Completed).ContentPath, "Frank Herbert - Dune.epub")
	_ = os.WriteFile(p, []byte("something else"), 0o644)
	_ = l.e.Remove(h, true)
	l.ticks(3)
	if _, err := os.Stat(p); err != nil {
		t.Error("deleted a file that was replaced by hand")
	}
}

func TestDeleteDoesNotFollowLinks(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune)
	h := l.add("Dune Frank Herbert")
	l.ticks(6)
	v := l.want(Completed)
	// Swap the job's folder for a link to somewhere else that holds a same-named, same-sized file.
	lib := t.TempDir()
	name := "Frank Herbert - Dune.epub"
	data, _ := os.ReadFile(filepath.Join(v.ContentPath, name))
	_ = os.WriteFile(filepath.Join(lib, name), data, 0o644)
	_ = os.RemoveAll(v.ContentPath)
	if err := os.Symlink(lib, v.ContentPath); err != nil {
		t.Fatal(err)
	}
	_ = l.e.Remove(h, true)
	l.ticks(3)
	if _, err := os.Stat(filepath.Join(lib, name)); err != nil {
		t.Error("followed a link out of the download folder")
	}
}

func TestDeleteWithoutFilesKeepsThem(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune)
	h := l.add("Dune Frank Herbert")
	l.ticks(6)
	p := l.want(Completed).ContentPath
	_ = l.e.Remove(h, false)
	l.ticks(3)
	if _, err := os.Stat(filepath.Join(p, "Frank Herbert - Dune.epub")); err != nil {
		t.Error(err)
	}
}

func TestCancelWhileRunning(t *testing.T) {
	l := newLab(t)
	d := `A\Bram Stoker - Dracula\`
	u := l.user("ann", true, d+`01.mp3`, d+`02.mp3`)
	u.Freeze = true
	h := l.add("Dracula Bram Stoker")
	l.ticks(4)
	_ = l.e.Remove(h, true)
	l.restart() // the clean-up must survive a restart as well
	l.ticks(12)
	if len(l.e.graves) != 0 || len(l.files()) != 0 {
		t.Error(len(l.e.graves), l.files())
	}
	for _, s := range l.fake.Transfers() {
		if s != "ann Completed, Cancelled" {
			t.Error(s)
		}
	}
}

func TestOldJobsAreCleared(t *testing.T) {
	l := newLab(t)
	l.user("ann", true, dune)
	l.add("Dune Frank Herbert")
	l.ticks(6)
	l.forward(13 * 24 * time.Hour)
	l.ticks(2)
	l.want(Completed)
	l.forward(2 * 24 * time.Hour)
	l.ticks(4)
	if len(l.e.List()) != 0 || len(l.files()) != 0 {
		t.Error(l.files())
	}
}

func TestUnknownHashAndDamagedFile(t *testing.T) {
	l := newLab(t)
	if l.e.Add(strings.Repeat("a", 40), "") == nil {
		t.Error("accepted a link from elsewhere")
	}
	_ = os.WriteFile(filepath.Join(l.cfg.DataDir, "jobs.json"), []byte("{oops"), 0o600)
	if _, err := New(l.cfg, l.client, slog.New(slog.NewTextHandler(io.Discard, nil)), l.now); err == nil {
		t.Error("started over a damaged file, which would lose track of downloads")
	}
}
