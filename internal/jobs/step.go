package jobs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/sireteanu/bookorbit-slskd-bridge/internal/books"
	"github.com/sireteanu/bookorbit-slskd-bridge/internal/slskd"
)

const (
	maxRequeues  = 2                // extra tries per user after a failed file
	maxErrors    = 5                // refusals by slskd before giving up on a user
	arriveWait   = 3 * time.Minute  // time for finished files to appear in the download folder
	optionalWait = 5 * time.Minute  // time for covers once the book itself is done
	settleWait   = 30 * time.Second // time for a last file to land after cancelling
	maxFiles     = 1500
)

// temporary errors say nothing about the user or the book, so nothing is counted against them.
func temporary(err error) bool {
	return errors.Is(err, slskd.ErrUnreachable) || errors.Is(err, slskd.ErrBusy) || errors.Is(err, slskd.ErrAuth) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// step moves one job forward. It returns true when there is more to do right away.
// Only one step runs per job, so it may read the job's attempts without the lock.
func (e *Engine) step(ctx context.Context, j *Job) bool {
	e.mu.Lock()
	removed, state := j.Removed, j.State
	e.mu.Unlock()
	if removed {
		e.stepRemoved(ctx, j)
		return false
	}
	for _, a := range j.Attempts {
		if !a.active() && !a.Clean {
			e.cleanUp(ctx, a, true)
		}
	}
	if state == Completed || state == Failed {
		return false
	}

	for i, a := range j.Attempts {
		if !a.active() {
			continue
		}
		done, err := e.poll(ctx, a)
		switch {
		case err != nil && temporary(err):
			e.log.Warn("waiting for slskd", "job", j.Hash[:12], "error", err)
			return false
		case err != nil:
			e.end(j, a, err.Error())
		case done:
			e.complete(j, i)
			return true
		}
	}
	return e.choose(ctx, j)
}

// choose decides between running attempts and starts new ones.
func (e *Engine) choose(ctx context.Context, j *Job) bool {
	now := e.now()
	var active []*Attempt
	var newest time.Time
	for _, a := range j.Attempts {
		if a.active() {
			active = append(active, a)
			if a.Started.After(newest) {
				newest = a.Started
			}
		}
	}
	// With two users queued, the first one to send anything wins.
	if len(active) > 1 {
		var win *Attempt
		for _, a := range active {
			if a.Progress.After(newest) && (win == nil || a.Progress.After(win.Progress)) {
				win = a
			}
		}
		if win != nil {
			for _, a := range active {
				if a != win {
					e.end(j, a, "another user started first")
				}
			}
			active = []*Attempt{win}
		}
	}
	more := len(j.Spare) > 0 && (len(j.Attempts) == 0 || (e.cfg.RetryUsers && len(j.Attempts) < e.cfg.MaxUsers))
	switch {
	case len(active) == 0 && !more:
		reason := "no user was found for this book"
		if n := len(j.Attempts); n > 0 {
			reason = j.Attempts[n-1].Reason
			if n > 1 {
				reason = fmt.Sprintf("%d users tried; the last one: %s", n, reason)
			}
		}
		e.log.Warn("job failed", "job", j.Hash[:12], "title", j.Title, "reason", reason)
		_ = e.update(func() { j.State, j.Reason, j.Finished = Failed, reason, now })
		return true
	case more && (len(active) == 0 || (len(active) == 1 && now.Sub(active[0].Progress) > e.cfg.QueueStall)):
		return e.start(ctx, j)
	}
	state := Queued
	for _, a := range active {
		if a.Bytes > 0 {
			state = Downloading
		}
	}
	e.mu.Lock()
	j.State = state
	e.mu.Unlock()
	return false
}

// start begins an attempt with the next user. It returns true if that user turned out to be useless.
func (e *Engine) start(ctx context.Context, j *Job) bool {
	src := j.Spare[0]
	a := &Attempt{Source: src, Dir: e.attemptDir(j), Started: e.now(), Progress: e.now(), Optional: map[string]bool{}}
	files, err := e.fileList(ctx, src, j.Format, a.Optional)
	if err != nil && temporary(err) {
		e.log.Warn("waiting for slskd", "job", j.Hash[:12], "error", err)
		return false
	}
	if err != nil {
		now := e.now()
		e.log.Info("user skipped", "job", j.Hash[:12], "user", src.User, "reason", err)
		_ = e.update(func() {
			a.Ended, a.Reason, a.Clean = now, err.Error(), true
			j.Spare, j.Attempts = j.Spare[1:], append(j.Attempts, a)
		})
		return true
	}
	a.Batches = batches(files)
	for _, f := range files {
		a.Total += f.Size
	}
	// Saved before anything is sent: after a crash the bridge still knows what it asked for.
	if e.update(func() { j.Spare, j.Attempts = j.Spare[1:], append(j.Attempts, a) }) != nil {
		return false
	}
	e.log.Info("asking user", "job", j.Hash[:12], "user", src.User, "files", len(files), "bytes", a.Total, "try", len(j.Attempts))
	return true
}

// fileList returns what to download. For folders it asks the user, because search results can
// leave tracks out, and half an audiobook must not be imported as a whole one.
func (e *Engine) fileList(ctx context.Context, src books.Source, format string, optional map[string]bool) ([]slskd.File, error) {
	if len(src.Folders) == 0 {
		return src.Files, nil
	}
	found := map[string]slskd.File{}
	required := 0
	for _, dir := range src.Folders {
		list, err := e.slskd.Browse(ctx, src.User, dir)
		if err != nil {
			if temporary(err) || errors.Is(err, slskd.ErrOffline) {
				return nil, err
			}
			if !holdsFiles(src, dir) {
				continue // only the parent of disc folders, asked in case there are more discs
			}
			return nil, fmt.Errorf("the user's folder could not be read: %w", err)
		}
		for _, d := range list {
			name := strings.TrimRight(d.Name, `\/`)
			if name != dir && !(books.Dir(name) == dir && books.IsDisc(books.Base(name))) {
				continue
			}
			sep := `\`
			if strings.Contains(dir, "/") && !strings.Contains(dir, `\`) {
				sep = "/"
			}
			for _, f := range d.Files {
				full := slskd.File{Filename: name + sep + books.Base(f.Filename), Size: f.Size}
				want, opt := books.WantFile(full, format)
				if _, dup := found[full.Filename]; !want || dup {
					continue
				}
				found[full.Filename] = full
				if opt {
					optional[full.Filename] = true
				} else {
					required++
				}
			}
		}
	}
	for _, f := range src.Files {
		if _, ok := found[f.Filename]; !ok {
			return nil, errors.New("the user's folder no longer has all the files from the search")
		}
	}
	if required == 0 || len(found) > maxFiles {
		return nil, fmt.Errorf("the user's folder has %d usable files, which is not one book", required)
	}
	out := make([]slskd.File, 0, len(found))
	for _, f := range found {
		out = append(out, f)
	}
	sortFiles(out)
	return out, nil
}

func holdsFiles(src books.Source, dir string) bool {
	for _, f := range src.Files {
		if books.Dir(f.Filename) == dir {
			return true
		}
	}
	return false
}

// batches gives every disc folder a destination of its own, so equal track names can't collide.
func batches(files []slskd.File) []Batch {
	index := map[string]int{}
	var out []Batch
	for _, f := range files {
		sub := ""
		if d := books.Base(books.Dir(f.Filename)); books.IsDisc(d) {
			sub = books.SafeName(d)
		}
		i, ok := index[sub]
		if !ok {
			i = len(out)
			index[sub] = i
			out = append(out, Batch{ID: slskd.UUID(), Sub: sub})
		}
		out[i].Files = append(out[i].Files, f)
	}
	return out
}

func sortFiles(f []slskd.File) {
	sort.Slice(f, func(i, j int) bool { return f[i].Filename < f[j].Filename })
}

type fileState struct {
	file     slskd.File
	sub      string
	transfer *slskd.Transfer
	ok       bool
}

// files reads the current state of every file of an attempt from slskd.
func (e *Engine) files(ctx context.Context, a *Attempt) ([]*fileState, error) {
	byName := map[string]*fileState{}
	var order []*fileState
	for _, b := range a.Batches {
		if !b.Posted {
			continue
		}
		transfers, err := e.slskd.Batch(ctx, b.ID)
		if err != nil && !errors.Is(err, slskd.ErrNotFound) {
			return nil, err
		}
		got := map[string]*slskd.Transfer{}
		for i := range transfers {
			got[transfers[i].Filename] = &transfers[i]
		}
		for _, f := range b.Files {
			s := byName[f.Filename]
			if s == nil {
				s = &fileState{file: f, sub: b.Sub}
				byName[f.Filename] = s
				order = append(order, s)
			}
			if t := got[f.Filename]; !s.ok {
				s.transfer = t // a later batch replaces an earlier failure
				s.ok = t != nil && t.Succeeded()
			}
		}
	}
	return order, nil
}

// poll sends what still has to be sent and checks progress. An error that is not temporary means
// this user can't deliver.
func (e *Engine) poll(ctx context.Context, a *Attempt) (done bool, err error) {
	for i := range a.Batches {
		if a.Batches[i].Posted {
			continue
		}
		b := a.Batches[i]
		dest := path.Join(e.cfg.SlskdSubdir, filepath.ToSlash(a.Dir), b.Sub)
		err := e.slskd.Enqueue(ctx, b.ID, a.Source.User, dest, b.Files)
		switch {
		case err == nil, errors.Is(err, slskd.ErrExists):
			_ = e.update(func() { a.Batches[i].Posted = true })
		case temporary(err), errors.Is(err, slskd.ErrOffline):
			return false, err
		default:
			_ = e.update(func() { a.Errors++ })
			if a.Errors >= maxErrors {
				return false, fmt.Errorf("slskd could not start the download: %w", err)
			}
			e.log.Warn("slskd refused a request, trying again", "user", a.Source.User, "error", err)
			return false, nil
		}
	}

	states, err := e.files(ctx, a)
	if err != nil {
		if temporary(err) {
			return false, err
		}
		return false, fmt.Errorf("%w: %v", slskd.ErrUnreachable, err)
	}
	now := e.now()
	var bytes int64
	var failed []*fileState
	var stuck []*slskd.Transfer
	waiting, optionalWaiting := 0, 0
	for _, s := range states {
		switch {
		case s.ok:
			bytes += s.file.Size
		case s.transfer == nil || s.transfer.Done():
			if !a.Optional[s.file.Filename] {
				failed = append(failed, s)
			}
		default:
			bytes += min(s.transfer.BytesTransferred, s.file.Size)
			if a.Optional[s.file.Filename] {
				optionalWaiting++
			} else {
				waiting++
			}
			if s.transfer.InProgress() {
				stuck = append(stuck, s.transfer)
			}
		}
	}
	if bytes != a.Bytes {
		grew := bytes > a.Bytes
		_ = e.update(func() {
			a.Bytes = bytes
			if grew {
				a.Progress = now
			}
		})
	}

	if waiting == 0 && len(failed) == 0 {
		if a.Verify.IsZero() {
			_ = e.update(func() { a.Verify = now })
		}
		if optionalWaiting > 0 && now.Sub(a.Verify) < optionalWait {
			return false, nil
		}
		return e.arrived(a, states, now)
	}

	// Started but silent: stop those files; the next look treats them as failed.
	if len(stuck) > 0 && now.Sub(a.Progress) > e.cfg.TransferStall {
		for _, t := range stuck {
			if err := e.slskd.Cancel(ctx, a.Source.User, t.ID, false); err != nil {
				return false, err
			}
		}
		e.log.Info("transfer stalled", "user", a.Source.User, "files", len(stuck))
		_ = e.update(func() { a.Progress = now })
		return false, nil
	}

	if len(failed) > 0 {
		reason := "slskd has no record of the download"
		if t := failed[0].transfer; t != nil {
			if reason = t.Exception; reason == "" {
				reason = t.State
			}
		}
		if a.Requeues >= maxRequeues {
			return false, fmt.Errorf("%d of %d files failed: %s", len(failed), len(states), reason)
		}
		if a.NextTry.IsZero() {
			_ = e.update(func() { a.NextTry = now.Add(time.Duration(a.Requeues+1) * time.Minute) })
			return false, nil
		}
		if now.Before(a.NextTry) {
			return false, nil
		}
		bySub := map[string]*Batch{}
		var retry []*Batch
		for _, s := range failed {
			b := bySub[s.sub]
			if b == nil {
				b = &Batch{ID: slskd.UUID(), Sub: s.sub}
				bySub[s.sub] = b
				retry = append(retry, b)
			}
			b.Files = append(b.Files, s.file)
		}
		e.log.Info("retrying files", "user", a.Source.User, "files", len(failed), "reason", reason)
		_ = e.update(func() {
			a.Requeues++
			a.NextTry = time.Time{}
			for _, b := range retry {
				a.Batches = append(a.Batches, *b)
			}
		})
		e.poke()
	}
	return false, nil
}

// arrived checks that slskd's finished files really are in the shared folder, and records them.
func (e *Engine) arrived(a *Attempt, states []*fileState, now time.Time) (bool, error) {
	placed, missing := e.locate(a, states)
	if missing > 0 {
		if now.Sub(a.Verify) < arriveWait {
			return false, nil
		}
		return false, fmt.Errorf("slskd finished, but %d files are not in %s. Check that the bridge's download folder and slskd's %q folder are the same folder on the server",
			missing, filepath.Join(e.cfg.DownloadDir, a.Dir), e.cfg.SlskdSubdir)
	}
	_ = e.update(func() { a.Placed = placed })
	return true, nil
}

// locate matches finished downloads to files on disk by folder, size and name. slskd may have
// added a suffix to a name, so an exact size in the attempt's own folder is enough.
func (e *Engine) locate(a *Attempt, states []*fileState) (placed []Placed, missing int) {
	root, err := os.OpenRoot(e.cfg.DownloadDir)
	if err != nil {
		return nil, len(states)
	}
	defer root.Close()
	bySub := map[string][]slskd.File{}
	for _, s := range states {
		if s.ok {
			bySub[s.sub] = append(bySub[s.sub], s.file)
		}
	}
	for sub, files := range bySub {
		dir := filepath.Join(a.Dir, sub)
		sizes := map[string]int64{}
		if d, err := root.Open(dir); err == nil {
			entries, _ := d.ReadDir(-1)
			d.Close()
			for _, en := range entries {
				if info, err := en.Info(); err == nil && info.Mode().IsRegular() {
					sizes[en.Name()] = info.Size()
				}
			}
		}
		take := func(name string) {
			placed = append(placed, Placed{filepath.Join(dir, name), sizes[name]})
			delete(sizes, name)
		}
		var rest []slskd.File
		for _, f := range files {
			if size, ok := sizes[books.Base(f.Filename)]; ok && size == f.Size {
				take(books.Base(f.Filename))
			} else {
				rest = append(rest, f)
			}
		}
		for _, f := range rest {
			name := ""
			for n, size := range sizes {
				if size == f.Size && strings.EqualFold(filepath.Ext(n), filepath.Ext(f.Filename)) {
					name = n
				}
			}
			if name == "" {
				missing++
			} else {
				take(name)
			}
		}
	}
	return placed, missing
}

func (e *Engine) complete(j *Job, winner int) {
	now := e.now()
	e.log.Info("job finished", "job", j.Hash[:12], "title", j.Title, "user", j.Attempts[winner].Source.User, "files", len(j.Attempts[winner].Placed))
	for i, a := range j.Attempts {
		if i != winner && a.active() {
			e.end(j, a, "another user finished first")
		}
	}
	_ = e.update(func() { j.State, j.Winner, j.Finished, j.Spare = Completed, winner, now, nil })
}

func (e *Engine) end(j *Job, a *Attempt, reason string) {
	now := e.now()
	e.log.Info("user dropped", "job", j.Hash[:12], "user", a.Source.User, "reason", reason)
	_ = e.update(func() { a.Ended, a.Reason = now, reason })
}

func (e *Engine) stepRemoved(ctx context.Context, j *Job) {
	clean := true
	for _, a := range j.Attempts {
		if a.active() {
			_ = e.update(func() { a.Ended = e.now() })
		}
		if !a.Clean {
			e.cleanUp(ctx, a, j.DeleteFiles)
		}
		clean = clean && a.Clean
	}
	if clean {
		_ = e.update(func() {
			for i, g := range e.graves {
				if g == j {
					e.graves = append(e.graves[:i], e.graves[i+1:]...)
					break
				}
			}
		})
	}
}

// cleanUp cancels an attempt's running downloads and, if wanted, deletes the files it received.
// It is repeated until slskd reports nothing running, so a file landing late is caught too.
func (e *Engine) cleanUp(ctx context.Context, a *Attempt, deleteFiles bool) {
	states, err := e.files(ctx, a)
	if err != nil {
		return
	}
	running := false
	for _, s := range states {
		if s.transfer != nil && !s.transfer.Done() {
			running = true
			_ = e.slskd.Cancel(ctx, a.Source.User, s.transfer.ID, false)
		}
	}
	if running || (len(a.Placed) == 0 && len(states) > 0 && e.now().Sub(a.Ended) < settleWait) {
		return
	}
	for _, s := range states {
		if s.transfer != nil {
			_ = e.slskd.Cancel(ctx, a.Source.User, s.transfer.ID, true) // clears it from slskd's list
		}
	}
	if deleteFiles {
		placed := a.Placed
		if len(placed) == 0 {
			placed, _ = e.locate(a, states)
		}
		e.deletePlaced(a, placed)
	}
	_ = e.update(func() { a.Clean = true })
}

// deletePlaced removes only files the bridge downloaded, and folders that are empty afterwards.
// os.Root refuses to leave the download folder, also through symlinks.
func (e *Engine) deletePlaced(a *Attempt, placed []Placed) {
	root, err := os.OpenRoot(e.cfg.DownloadDir)
	if err != nil {
		e.log.Error("can't open the download folder", "error", err)
		return
	}
	defer root.Close()
	dirs := map[string]bool{a.Dir: true}
	for _, p := range placed {
		info, err := root.Lstat(p.Path)
		if err != nil {
			continue
		}
		if !info.Mode().IsRegular() || info.Size() != p.Size {
			e.log.Warn("file changed since download, leaving it", "file", p.Path)
			continue
		}
		if err := root.Remove(p.Path); err != nil {
			e.log.Error("could not delete", "file", p.Path, "error", err)
		}
		dirs[filepath.Dir(p.Path)] = true
	}
	for d := range dirs {
		if d != a.Dir {
			_ = root.Remove(d) // fails on purpose when not empty
		}
	}
	if root.Remove(a.Dir) == nil {
		_ = root.Remove(filepath.Dir(a.Dir))
	}
}
