package bitbucket

import (
	"context"
	"net/http"
	"sync"
	"testing"
)

// flakyAPI fails the first request of one method with one status, then hands every request
// to the comment fake. It counts the requests of that method, failed ones included.
type flakyAPI struct {
	commentAPI
	method string
	status int

	mu    sync.Mutex
	seen  int
	fails int
}

func (a *flakyAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == a.method {
		a.mu.Lock()
		a.seen++
		fail := a.fails == 0
		if fail {
			a.fails++
		}
		a.mu.Unlock()
		if fail {
			w.WriteHeader(a.status)
			return
		}
	}
	a.commentAPI.ServeHTTP(w, r)
}

// A 500 on the create may mean the comment exists. A second POST would put two preview
// comments on the pull request, so the report fails and the next one finds the comment.
func TestCreateCommentDoesNotRetryA500(t *testing.T) {
	api := &flakyAPI{method: http.MethodPost, status: http.StatusInternalServerError}
	c, _ := newTestClient(t, api)

	if err := c.upsertComment(context.Background(), skipReport(false)); err == nil {
		t.Fatal("upsertComment returned no error after a 500 on the create")
	}
	if api.seen != 1 {
		t.Errorf("comment POSTs = %d, want 1", api.seen)
	}
}

// A 429 is refused before Bitbucket acts, so the create still retries it.
func TestCreateCommentRetriesA429(t *testing.T) {
	api := &flakyAPI{method: http.MethodPost, status: http.StatusTooManyRequests}
	c, _ := newTestClient(t, api)

	if err := c.upsertComment(context.Background(), skipReport(false)); err != nil {
		t.Fatal(err)
	}
	if api.seen != 2 || api.posts != 1 {
		t.Errorf("comment POSTs = %d, created = %d; want 2 sent and 1 created", api.seen, api.posts)
	}
}

// A GET is safe to send twice, so a 500 on it is still retried.
func TestReadRetriesA500(t *testing.T) {
	api := &flakyAPI{method: http.MethodGet, status: http.StatusInternalServerError}
	c, _ := newTestClient(t, api)

	if err := c.upsertComment(context.Background(), skipReport(false)); err != nil {
		t.Fatal(err)
	}
	if api.seen != 2 || api.posts != 1 {
		t.Errorf("comment GETs = %d, created = %d; want 2 sent and 1 created", api.seen, api.posts)
	}
}
