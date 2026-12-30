// Package slskd is a small client for the slskd calls the bridge needs (slskd 0.26.0 or newer).
package slskd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	ErrOffline  = errors.New("the Soulseek user is offline")
	ErrBusy     = errors.New("slskd is busy")
	ErrExists   = errors.New("slskd already has this batch")
	ErrNotFound = errors.New("not found in slskd")
	ErrAuth     = errors.New("slskd rejected the API key (it needs the readwrite role)")
	// ErrUnreachable covers network trouble and timeouts: nothing is known about the request.
	ErrUnreachable = errors.New("slskd could not be reached")
	errTimeout     = errors.New("timed out")
)

type File struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

type Response struct {
	Username          string `json:"username"`
	HasFreeUploadSlot bool   `json:"hasFreeUploadSlot"`
	QueueLength       int64  `json:"queueLength"`
	UploadSpeed       int    `json:"uploadSpeed"`
	Files             []File `json:"files"` // locked files arrive separately and are ignored
}

type Transfer struct {
	ID               string `json:"id"`
	Username         string `json:"username"`
	Filename         string `json:"filename"`
	Size             int64  `json:"size"`
	State            string `json:"state"`
	BytesTransferred int64  `json:"bytesTransferred"`
	PlaceInQueue     *int   `json:"placeInQueue"`
	Exception        string `json:"exception"`
}

func (t Transfer) has(s string) bool {
	for _, p := range strings.Split(t.State, ",") {
		if strings.TrimSpace(p) == s {
			return true
		}
	}
	return false
}
func (t Transfer) Done() bool       { return t.has("Completed") }
func (t Transfer) Succeeded() bool  { return t.Done() && t.has("Succeeded") }
func (t Transfer) InProgress() bool { return t.has("InProgress") }

type Directory struct {
	Name  string `json:"name"`
	Files []File `json:"files"`
}

type Client struct {
	base, key string
	http      *http.Client
	searchMu  sync.Mutex
}

func New(base, key string) *Client {
	return &Client{base: base + "/api/v0", key: key, http: &http.Client{
		// The key travels in a header, so a redirect must never carry it elsewhere.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (c *Client) do(ctx context.Context, timeout time.Duration, method, path string, in, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-Key", c.key)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", ErrUnreachable, errTimeout)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 128<<20))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	switch {
	case res.StatusCode == 401 || res.StatusCode == 403:
		return ErrAuth
	case res.StatusCode == 404:
		return ErrNotFound
	case res.StatusCode == 409:
		return ErrExists
	case res.StatusCode == 429:
		return ErrBusy
	case res.StatusCode >= 300:
		msg := strings.TrimSpace(string(data))
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return fmt.Errorf("slskd answered %d: %s", res.StatusCode, msg)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("slskd sent an answer the bridge can't read: %w", err)
		}
	}
	return nil
}

// Version returns slskd's version, such as "0.26.2".
func (c *Client) Version(ctx context.Context) (string, error) {
	var app struct {
		Version struct {
			Current string `json:"current"`
			Full    string `json:"full"`
		} `json:"version"`
	}
	err := c.do(ctx, 10*time.Second, "GET", "/application", nil, &app)
	if app.Version.Current == "" {
		app.Version.Current = app.Version.Full
	}
	return app.Version.Current, err
}

// AtLeast compares the first two version numbers. An unreadable version returns ok=false.
func AtLeast(v string, major, minor int) (result, ok bool) {
	p := strings.SplitN(v, ".", 3)
	if len(p) < 2 {
		return false, false
	}
	a, e1 := strconv.Atoi(p[0])
	b, e2 := strconv.Atoi(p[1])
	if e1 != nil || e2 != nil {
		return false, false
	}
	return a > major || (a == major && b >= minor), true
}

type search struct {
	ID        string  `json:"id"`
	State     string  `json:"state"`
	FileCount int     `json:"fileCount"`
	EndedAt   *string `json:"endedAt"`
}

// Search runs one network search. It stops at the deadline, or earlier if nothing at all has
// been found after empty. slskd only hands over results once a search has ended.
func (c *Client) Search(ctx context.Context, text string, empty time.Duration, deadline time.Time) ([]Response, error) {
	const finish = 2 * time.Second // kept back for stopping the search and reading the results
	start := time.Now()
	id := UUID()
	in := map[string]any{"id": id, "searchText": text, "searchTimeout": 5000, "responseLimit": 250, "fileLimit": 10000}
	for {
		// slskd accepts one new search at a time.
		c.searchMu.Lock()
		err := c.do(ctx, 8*time.Second, "POST", "/searches", in, nil)
		c.searchMu.Unlock()
		if err == nil {
			break
		}
		if !errors.Is(err, ErrBusy) || time.Now().Add(finish).After(deadline) {
			return nil, err
		}
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return nil, err
		}
	}
	// Tidy up slskd's search list whatever happens, even if BookOrbit has hung up.
	defer func() {
		go func() { _ = c.do(context.Background(), 10*time.Second, "DELETE", "/searches/"+id, nil, nil) }()
	}()

	stopped := false
	for {
		if err := sleep(ctx, 300*time.Millisecond); err != nil {
			return nil, err
		}
		var s search
		if err := c.do(ctx, 5*time.Second, "GET", "/searches/"+id, nil, &s); err != nil {
			return nil, err
		}
		// "Completed" can appear just before the results are saved; endedAt arrives with them.
		if s.EndedAt != nil {
			break
		}
		now := time.Now()
		if !stopped && (now.Add(finish).After(deadline) || (s.FileCount == 0 && now.Sub(start) > empty)) {
			stopped = true
			if err := c.do(ctx, 5*time.Second, "PUT", "/searches/"+id, nil, nil); err != nil && !errors.Is(err, ErrNotFound) {
				return nil, err
			}
		}
		if now.After(deadline.Add(time.Second)) {
			return nil, errors.New("slskd did not finish the search in time")
		}
	}
	var out []Response
	err := c.do(ctx, 10*time.Second, "GET", "/searches/"+id+"/responses", nil, &out)
	return out, err
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// Browse lists one folder of a user's share, with any subfolders the user's client includes.
func (c *Client) Browse(ctx context.Context, user, dir string) ([]Directory, error) {
	var out []Directory
	err := c.do(ctx, 60*time.Second, "POST", "/users/"+url.PathEscape(user)+"/directory", map[string]string{"directory": dir}, &out)
	if errors.Is(err, ErrNotFound) {
		return nil, ErrOffline
	}
	if errors.Is(err, errTimeout) { // slskd answers quickly by itself, so it is the user who is silent
		return nil, errors.New("the user did not answer")
	}
	return out, err
}

// Enqueue asks slskd to download files into dest, a folder relative to slskd's downloads folder.
func (c *Client) Enqueue(ctx context.Context, id, user, dest string, files []File) error {
	in := map[string]any{"id": id, "username": user, "files": files, "options": map[string]string{"destination": dest}}
	err := c.do(ctx, 4*time.Minute, "POST", "/transfers/downloads/batches", in, nil)
	if errors.Is(err, ErrNotFound) {
		return ErrOffline
	}
	return err
}

// Batch returns the transfers of one batch.
func (c *Client) Batch(ctx context.Context, id string) ([]Transfer, error) {
	var out struct {
		Transfers []Transfer `json:"transfers"`
	}
	err := c.do(ctx, 15*time.Second, "GET", "/transfers/downloads/batches/"+id, nil, &out)
	return out.Transfers, err
}

// Cancel stops one download. With remove it also clears a finished entry from slskd's list.
func (c *Client) Cancel(ctx context.Context, user, id string, remove bool) error {
	err := c.do(ctx, 10*time.Second, "DELETE", fmt.Sprintf("/transfers/downloads/%s/%s?remove=%t", url.PathEscape(user), id, remove), nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// UUID returns a random version 4 UUID.
func UUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
