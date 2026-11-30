package store

import (
	"net/http"
	"strings"
	"sync"
)

// Bunny Database runs several instances behind one hostname. Over
// Hrana-over-HTTP a stream (a transaction, or a sql.Conn that keeps its
// baton) is pinned to one instance: every pipeline response carries a baton
// and a base_url, and the next request of that stream must go to base_url.
//
// libsql-client-go follows base_url for the URL but always sets the Host
// header to the host of the URL it was opened with (hranaV2.go,
// sendPipelineRequest: req.Host = host). The database front end routes on
// that header, so follow-up requests land on an arbitrary instance and fail
// with "Received an invalid baton" - every multi-request transaction breaks
// once there is more than one instance.
//
// The driver sends through http.DefaultClient and offers no hook for its
// client or the header, so the only seam is wrapping that client's
// transport. The wrapper clears Host on pipeline requests whose Host
// differs from their URL, so Go uses the URL's host. The driver only sets
// a different Host on purpose with its WithProxy option, which this
// package never uses; every other request passes through untouched.

var installPipelineHostFix = sync.OnceFunc(func() {
	next := http.DefaultClient.Transport
	if next == nil {
		next = http.DefaultTransport
	}
	http.DefaultClient.Transport = pipelineHostFix{next: next}
})

type pipelineHostFix struct {
	next http.RoundTripper
}

func (t pipelineHostFix) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Host != "" && req.Host != req.URL.Host && isPipelinePath(req.URL.Path) {
		// A RoundTripper must not modify the caller's request.
		req = req.Clone(req.Context())
		req.Host = ""
	}
	return t.next.RoundTrip(req)
}

func isPipelinePath(path string) bool {
	return strings.HasSuffix(path, "/v2/pipeline") || strings.HasSuffix(path, "/v3/pipeline")
}
