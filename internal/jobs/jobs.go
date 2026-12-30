// Package jobs downloads books through slskd and remembers them across restarts.
package jobs

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/books"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/config"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/slskd"
)

type State string

const (
	Queued      State = "queued"
	Downloading State = "downloading"
	Completed   State = "completed"
	Failed      State = "failed"
)

// Batch is one slskd request: files that share a destination folder. The ID is saved before the
// request is sent, so a restart can tell whether slskd received it.
type Batch struct {
	ID     string       `json:"id"`
	Sub    string       `json:"sub"` // folder below the attempt's own folder
	Files  []slskd.File `json:"files"`
	Posted bool         `json:"posted"`
}

// Placed is a file the bridge saw arrive. Only these are ever deleted.
type Placed struct {
	Path string `json:"path"` // relative to the download folder
	Size int64  `json:"size"`
}

// Attempt is one try with one user. Every attempt has a folder of its own.
type Attempt struct {
	Source   books.Source    `json:"source"`
	Dir      string          `json:"dir"`
	Batches  []Batch         `json:"batches"`
	Optional map[string]bool `json:"optional,omitempty"`
	Bytes    int64           `json:"bytes"`
	Total    int64           `json:"total"`
	Started  time.Time       `json:"started"`
	Progress time.Time       `json:"progress"`
	Verify   time.Time       `json:"verify,omitzero"`
	Requeues int             `json:"requeues"`
	NextTry  time.Time       `json:"next_try,omitzero"`
	Errors   int             `json:"errors"`
	Ended    time.Time       `json:"ended,omitzero"` // failed or replaced
	Reason   string          `json:"reason,omitempty"`
	Clean    bool            `json:"clean"` // nothing left to cancel or delete
	Placed   []Placed        `json:"placed,omitempty"`
}

func (a *Attempt) active() bool { return a.Ended.IsZero() }

type Job struct {
	Hash     string         `json:"hash"`
	Title    string         `json:"title"`
	Format   string         `json:"format"`
	Category string         `json:"category"`
	State    State          `json:"state"`
	Reason   string         `json:"reason,omitempty"`
	Size     int64          `json:"size"`
	Added    time.Time      `json:"added"`
	Finished time.Time      `json:"finished,omitzero"`
	Spare    []books.Source `json:"spare,omitempty"` // users not tried yet
	Attempts []*Attempt     `json:"attempts,omitempty"`
	Winner   int            `json:"winner"` // index of the finished attempt, or -1

	Removed     bool `json:"removed,omitempty"`
	DeleteFiles bool `json:"delete_files,omitempty"`

	busy bool
}

// View is a read-only summary of a job.
type View struct {
	Hash, Title, Category, Reason, ContentPath, User string
	State                                            State
	Size, Bytes                                      int64
	Tries                                            int
	Added, Finished                                  time.Time
}

type slskdClient interface {
	Browse(ctx context.Context, user, dir string) ([]slskd.Directory, error)
	Enqueue(ctx context.Context, id, user, dest string, files []slskd.File) error
	Batch(ctx context.Context, id string) ([]slskd.Transfer, error)
	Cancel(ctx context.Context, user, id string, remove bool) error
}

// Engine owns all jobs. Network calls run outside the lock, one at a time for each job.
type Engine struct {
	cfg   config.Config
	slskd slskdClient
	log   *slog.Logger
	now   func() time.Time

	mu     sync.Mutex
	jobs   map[string]*Job
	graves []*Job // removed jobs that still need cancelling or cleaning up
	offers map[string]books.Offer
	dirty  bool
	wake   chan struct{}
	wg     sync.WaitGroup
}

type saved struct {
	Jobs   map[string]*Job `json:"jobs"`
	Graves []*Job          `json:"graves"`
}

const (
	offerLife  = 48 * time.Hour
	offerLimit = 2000
)

func New(cfg config.Config, c slskdClient, log *slog.Logger, now func() time.Time) (*Engine, error) {
	e := &Engine{cfg: cfg, slskd: c, log: log, now: now, jobs: map[string]*Job{}, offers: map[string]books.Offer{}, wake: make(chan struct{}, 1)}
	s := saved{Jobs: e.jobs}
	if err := loadJSON(e.jobsFile(), &s); err != nil {
		return nil, err
	}
	if s.Jobs != nil {
		e.jobs = s.Jobs
	}
	e.graves = s.Graves
	if err := loadJSON(e.offersFile(), &e.offers); err != nil {
		log.Warn("ignoring saved search results", "error", err)
		e.offers = map[string]books.Offer{}
	}
	return e, nil
}

func (e *Engine) jobsFile() string   { return filepath.Join(e.cfg.DataDir, "jobs.json") }
func (e *Engine) offersFile() string { return filepath.Join(e.cfg.DataDir, "offers.json") }

// saveLocked must be called with the lock held.
func (e *Engine) saveLocked() error {
	err := saveJSON(e.jobsFile(), saved{e.jobs, e.graves})
	e.dirty = err != nil
	if err != nil {
		e.log.Error("could not save jobs", "error", err)
	}
	return err
}

// update changes job data under the lock and saves it.
func (e *Engine) update(f func()) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	f()
	return e.saveLocked()
}

// Remember keeps search results so a later "add" can find them, also after a restart.
func (e *Engine) Remember(offers []books.Offer) {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	for _, o := range offers {
		e.offers[o.Hash] = o
	}
	var keys []string
	for h, o := range e.offers {
		if now.Sub(o.Seen) > offerLife {
			delete(e.offers, h)
		} else {
			keys = append(keys, h)
		}
	}
	if len(keys) > offerLimit {
		sort.Slice(keys, func(i, j int) bool { return e.offers[keys[i]].Seen.Before(e.offers[keys[j]].Seen) })
		for _, h := range keys[:len(keys)-offerLimit] {
			delete(e.offers, h)
		}
	}
	if err := saveJSON(e.offersFile(), e.offers); err != nil {
		e.log.Error("could not save search results", "error", err)
	}
}

var ErrUnknown = errors.New("that link did not come from this bridge, or is more than two days old")

// Add starts a download, or picks an existing one up again. Trouble with slskd or the user is
// reported later through the job's state: BookOrbit treats a refused add as "this download client
// is broken" and stops offering it every other result.
func (e *Engine) Add(hash, category string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	offer, known := e.offers[hash]
	if j := e.jobs[hash]; j != nil {
		gone := j.State == Completed && !e.onDisk(j)
		if (j.State != Failed && !gone) || !known {
			if category != "" {
				j.Category = category
			}
			if j.State == Failed {
				return ErrUnknown
			}
			return e.saveLocked()
		}
		e.buryLocked(j, true)
	}
	if !known {
		return ErrUnknown
	}
	e.jobs[hash] = &Job{Hash: hash, Title: offer.Title, Format: offer.Format, Category: category, State: Queued,
		Size: offer.Size, Added: e.now(), Spare: append([]books.Source{}, offer.Sources...), Winner: -1}
	if err := e.saveLocked(); err != nil {
		delete(e.jobs, hash)
		return err
	}
	e.log.Info("job added", "job", hash[:12], "title", offer.Title, "users", len(offer.Sources))
	e.poke()
	return nil
}

// onDisk is false once somebody has deleted a finished job's files by hand.
func (e *Engine) onDisk(j *Job) bool {
	if j.Winner < 0 || j.Winner >= len(j.Attempts) {
		return false
	}
	for _, p := range j.Attempts[j.Winner].Placed {
		if _, err := os.Stat(filepath.Join(e.cfg.DownloadDir, p.Path)); err != nil {
			return false
		}
	}
	return true
}

func (e *Engine) buryLocked(j *Job, deleteFiles bool) {
	delete(e.jobs, j.Hash)
	j.Removed, j.DeleteFiles = true, deleteFiles
	e.graves = append(e.graves, j)
}

// Remove forgets a job, cancels what is still running, and deletes its files if asked.
func (e *Engine) Remove(hash string, deleteFiles bool) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	j := e.jobs[hash]
	if j == nil {
		return nil
	}
	e.buryLocked(j, deleteFiles)
	e.log.Info("job removed", "job", hash[:12], "title", j.Title, "delete_files", deleteFiles)
	e.poke()
	return e.saveLocked()
}

func (e *Engine) List() []View {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]View, 0, len(e.jobs))
	for _, j := range e.jobs {
		v := View{Hash: j.Hash, Title: j.Title, Category: j.Category, Reason: j.Reason, State: j.State, Size: j.Size, Tries: len(j.Attempts), Added: j.Added, Finished: j.Finished}
		if a := j.shown(); a != nil {
			v.User, v.Bytes = a.Source.User, a.Bytes
			v.ContentPath = filepath.Join(e.cfg.DownloadDir, a.Dir)
			if a.Total > 0 {
				v.Size = a.Total
			}
		} else {
			// BookOrbit wants a location even before the first file is requested.
			v.ContentPath = filepath.Join(e.cfg.DownloadDir, j.Hash[:12]+"-0", books.SafeName(j.Title))
		}
		if j.State == Completed {
			v.Bytes = v.Size
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Hash < out[k].Hash })
	return out
}

// shown is the attempt to report on: the finished one, else the furthest along.
func (j *Job) shown() *Attempt {
	if j.Winner >= 0 && j.Winner < len(j.Attempts) {
		return j.Attempts[j.Winner]
	}
	var pick *Attempt
	for _, a := range j.Attempts {
		if pick == nil || (a.active() && !pick.active()) || (a.active() == pick.active() && a.Bytes > pick.Bytes) {
			pick = a
		}
	}
	return pick
}

func (e *Engine) poke() {
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// Run works on all jobs until ctx ends, then waits for running steps to stop.
func (e *Engine) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	defer e.wg.Wait()
	for {
		e.tick(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.wake:
		}
	}
}

func (e *Engine) tick(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.dirty {
		_ = e.saveLocked()
	}
	var work []*Job
	for _, j := range e.jobs {
		if e.expired(j) {
			e.log.Info("clearing old job", "job", j.Hash[:12], "title", j.Title)
			e.buryLocked(j, true)
			_ = e.saveLocked()
		} else {
			work = append(work, j)
		}
	}
	for _, j := range append(work, e.graves...) {
		if j.busy {
			continue
		}
		j.busy = true
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			again := e.step(ctx, j)
			e.mu.Lock()
			j.busy = false
			e.mu.Unlock()
			if again && ctx.Err() == nil {
				e.poke()
			}
		}()
	}
}

func (e *Engine) expired(j *Job) bool {
	return e.cfg.KeepDays > 0 && !j.Finished.IsZero() && e.now().Sub(j.Finished) > time.Duration(e.cfg.KeepDays)*24*time.Hour
}

func (e *Engine) attemptDir(j *Job) string {
	// The time makes the folder unique even when the same book is added again later.
	return filepath.Join(j.Hash[:12]+"-"+strconv.FormatInt(e.now().UnixMilli(), 36)+strconv.Itoa(len(j.Attempts)+1), books.SafeName(j.Title))
}
