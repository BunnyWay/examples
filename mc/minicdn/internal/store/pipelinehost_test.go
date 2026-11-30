package store

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// fakeDB plays a database with one instance behind a generic hostname.
// Any server may start a stream, but its response pins the stream to the
// instance (base_url), and the instance accepts a baton only when the
// request is addressed to it by Host, which is how Bunny Database's front
// end routes.
type fakeDB struct {
	mu       sync.Mutex
	batons   map[string]bool
	n        int
	generic  *httptest.Server
	instance *httptest.Server
	rejected []string // follow-ups that arrived with the wrong Host
	pinned   int      // follow-ups the instance accepted
}

func newFakeDB(t *testing.T) *fakeDB {
	db := &fakeDB{batons: make(map[string]bool)}
	db.generic = httptest.NewServer(db.handler(false))
	db.instance = httptest.NewServer(db.handler(true))
	t.Cleanup(db.generic.Close)
	t.Cleanup(db.instance.Close)
	return db
}

func (db *fakeDB) handler(isInstance bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Baton    string `json:"baton"`
			Requests []struct {
				Type string `json:"type"`
			} `json:"requests"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		db.mu.Lock()
		defer db.mu.Unlock()

		if req.Baton != "" {
			instanceHost := strings.TrimPrefix(db.instance.URL, "http://")
			if !isInstance || r.Host != instanceHost || !db.batons[req.Baton] {
				db.rejected = append(db.rejected, "Host "+r.Host+", want "+instanceHost)
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": "Received an invalid baton"})
				return
			}
			db.pinned++
		}

		var results []map[string]any
		for _, sr := range req.Requests {
			res := map[string]any{"type": sr.Type}
			if sr.Type == "execute" {
				res["result"] = map[string]any{"cols": []any{}, "rows": []any{}, "affected_row_count": 0}
			}
			results = append(results, map[string]any{"type": "ok", "response": res})
		}
		db.n++
		baton := "baton-" + strconv.Itoa(db.n)
		db.batons[baton] = true
		json.NewEncoder(w).Encode(map[string]any{"baton": baton, "base_url": db.instance.URL, "results": results})
	}
}

// A transaction is several requests on one stream. The generic hostname
// hands the stream to an instance via base_url; the follow-ups must reach
// that instance with its own Host header.
func TestTransactionFollowsBaseURL(t *testing.T) {
	db := newFakeDB(t)
	s, err := Open(context.Background(), db.generic.URL, "")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.inTx(context.Background(), func(tx querier) error {
		_, err := tx.ExecContext(context.Background(), `INSERT INTO meta (key, value) VALUES ('a', 'b')`)
		return err
	})
	if err != nil {
		t.Fatalf("transaction failed: %v", err)
	}
	db.mu.Lock()
	defer db.mu.Unlock()
	if len(db.rejected) > 0 {
		t.Errorf("instance rejected follow-ups: %v", db.rejected)
	}
	if db.pinned < 2 {
		t.Errorf("%d follow-up requests reached the instance, want at least 2 (statement, COMMIT)", db.pinned)
	}
}

func TestPipelineHostFixLeavesOtherRequestsAlone(t *testing.T) {
	var got *http.Request
	fix := pipelineHostFix{next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})}
	tests := []struct {
		url, host, wantHost string
	}{
		{"https://inst-1.example/v2/pipeline", "db.example", ""},       // pinned stream: fixed
		{"https://inst-1.example/v3/pipeline", "db.example", ""},       // newer protocol too
		{"https://db.example/v2/pipeline", "db.example", "db.example"}, // same host: unchanged
		{"https://db.example/v2/pipeline", "", ""},                     // no Host set: unchanged
		{"https://inst-1.example/healthz", "db.example", "db.example"}, // not a pipeline: unchanged
		{"https://api.example/v2/pipelines", "other.example", "other.example"},
	}
	for _, tt := range tests {
		u, _ := url.Parse(tt.url)
		req := &http.Request{Method: "POST", URL: u, Host: tt.host, Header: http.Header{"X-A": {"1"}}}
		if _, err := fix.RoundTrip(req); err != nil {
			t.Fatal(err)
		}
		if got.Host != tt.wantHost || got.URL.String() != tt.url || got.Header.Get("X-A") != "1" {
			t.Errorf("%s Host=%q: sent Host=%q URL=%s", tt.url, tt.host, got.Host, got.URL)
		}
		if req.Host != tt.host {
			t.Errorf("%s: the caller's request was modified", tt.url)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
