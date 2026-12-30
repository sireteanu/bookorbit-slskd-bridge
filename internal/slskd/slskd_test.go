package slskd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestAtLeast(t *testing.T) {
	for v, want := range map[string][2]bool{"0.26.2": {true, true}, "0.26.0-beta": {true, true}, "0.25.1": {false, true}, "1.0.0": {true, true}, "dev": {false, false}} {
		if r, ok := AtLeast(v, 0, 26); r != want[0] || ok != want[1] {
			t.Error(v, r, ok)
		}
	}
}

func TestTransferStates(t *testing.T) {
	for s, want := range map[string][3]bool{"Completed, Succeeded": {true, true, false}, "Completed, Errored": {true, false, false}, "Queued, Remotely": {}, "InProgress": {false, false, true}} {
		x := Transfer{State: s}
		if x.Done() != want[0] || x.Succeeded() != want[1] || x.InProgress() != want[2] {
			t.Error(s)
		}
	}
}

func TestKeyIsNotSentOnRedirect(t *testing.T) {
	leaked := false
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { leaked = r.Header.Get("X-API-Key") != "" }))
	defer other.Close()
	s := httptest.NewServer(http.RedirectHandler(other.URL, 302))
	defer s.Close()
	if _, err := New(s.URL, "key").Version(context.Background()); err == nil || leaked {
		t.Error(err, leaked)
	}
}

func TestWrongKey(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(401) }))
	defer s.Close()
	if _, err := New(s.URL, "key").Version(context.Background()); !errors.Is(err, ErrAuth) {
		t.Error(err)
	}
}
