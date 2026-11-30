package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type apiClient struct {
	t     *testing.T
	base  string
	token string
}

// call sends a JSON request and decodes the response into out (if not nil).
func (c apiClient) call(method, path, body string, out any) int {
	c.t.Helper()
	req, _ := http.NewRequest(method, c.base+"/api/v1"+path, strings.NewReader(body))
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			c.t.Fatalf("%s %s: decode %q: %v", method, path, data, err)
		}
	}
	return res.StatusCode
}

type errorBody struct {
	Error apiError `json:"error"`
}

func TestAPIAuth(t *testing.T) {
	testStore(t)
	_, disabled := testServer(t, Config{})
	_, enabled := testServer(t, Config{APIToken: testToken})

	tests := []struct {
		name   string
		ts     *httptest.Server
		token  string
		want   int
		wantCo string
	}{
		{"disabled", disabled, testToken, http.StatusNotFound, "api_disabled"},
		{"no token", enabled, "", http.StatusUnauthorized, "unauthorized"},
		{"wrong token", enabled, "nope", http.StatusUnauthorized, "unauthorized"},
		{"token prefix", enabled, testToken[:4], http.StatusUnauthorized, "unauthorized"},
		{"valid", enabled, testToken, http.StatusOK, ""},
	}
	for _, tt := range tests {
		var body errorBody
		status := apiClient{t, tt.ts.URL, tt.token}.call("GET", "/status", "", &body)
		if status != tt.want || body.Error.Code != tt.wantCo {
			t.Errorf("%s: status %d code %q, want %d %q", tt.name, status, body.Error.Code, tt.want, tt.wantCo)
		}
	}

	// A browser session does not open the API.
	b := newBrowser(t, enabled)
	b.login()
	if res, _ := b.get("/api/v1/status"); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("session cookie on the API: status %d, want 401", res.StatusCode)
	}
}

func TestAPIZones(t *testing.T) {
	st := testStore(t)
	_, ts := testServer(t, Config{APIToken: testToken})
	api := apiClient{t, ts.URL, testToken}
	name := uniqueName("api")
	deleteZoneByName(t, st, name)
	host := name + ".example.test"

	// Create with defaults.
	var z struct {
		ID           int64    `json:"id"`
		Name         string   `json:"name"`
		Hostnames    []string `json:"hostnames"`
		OriginURL    string   `json:"origin_url"`
		ServeStale   bool     `json:"serve_stale"`
		CacheEnabled bool     `json:"cache_enabled"`
		CacheTTL     int      `json:"cache_ttl_seconds"`
	}
	body := `{"name":"` + name + `","hostnames":["` + host + `"],"origin_url":"https://o.example.test/"}`
	if status := api.call("POST", "/zones", body, &z); status != http.StatusCreated {
		t.Fatalf("create: status %d", status)
	}
	if z.ID == 0 || z.OriginURL != "https://o.example.test" || !z.CacheEnabled || z.CacheTTL != 3600 {
		t.Errorf("created zone = %+v", z)
	}
	id := "/zones/" + itoa(z.ID)

	// Partial update keeps omitted fields.
	if status := api.call("PUT", id, `{"serve_stale":false,"cache_ttl_seconds":60}`, &z); status != http.StatusOK {
		t.Fatalf("update: status %d", status)
	}
	if z.ServeStale || z.CacheTTL != 60 || z.Name != name || len(z.Hostnames) != 1 {
		t.Errorf("updated zone = %+v", z)
	}

	// Error shapes.
	errorTests := []struct {
		name, method, path, body string
		want                     int
		code, field              string
	}{
		{"validation", "POST", "/zones", `{"name":"Bad Name","hostnames":[],"origin_url":"x"}`, http.StatusUnprocessableEntity, "validation_failed", "name"},
		{"conflict", "POST", "/zones", `{"name":"` + uniqueName("dup") + `","hostnames":["` + host + `"],"origin_url":"https://o.example.test"}`, http.StatusConflict, "conflict", "hostnames"},
		{"bad json", "POST", "/zones", `{"name":`, http.StatusBadRequest, "bad_request", ""},
		{"unknown field", "PUT", id, `{"serve_stael":true}`, http.StatusBadRequest, "bad_request", ""},
		{"missing zone", "GET", "/zones/999999999", "", http.StatusNotFound, "not_found", ""},
		{"bad id", "GET", "/zones/abc", "", http.StatusNotFound, "not_found", ""},
		{"bad purge kind", "POST", id + "/purge", `{"kind":"some","pattern":"/x"}`, http.StatusUnprocessableEntity, "validation_failed", "kind"},
		{"foreign purge host", "POST", id + "/purge", `{"kind":"url","pattern":"https://other.example.org/x"}`, http.StatusUnprocessableEntity, "validation_failed", "pattern"},
		{"bad hours", "GET", id + "/stats?hours=9999", "", http.StatusBadRequest, "bad_request", ""},
		{"no endpoint", "GET", "/nope", "", http.StatusNotFound, "not_found", ""},
	}
	for _, tt := range errorTests {
		var e errorBody
		status := api.call(tt.method, tt.path, tt.body, &e)
		if status != tt.want || e.Error.Code != tt.code {
			t.Errorf("%s: status %d code %q, want %d %q", tt.name, status, e.Error.Code, tt.want, tt.code)
		}
		if tt.field != "" && (len(e.Error.Fields) == 0 || e.Error.Fields[0].Field != tt.field) {
			t.Errorf("%s: fields %+v, want first field %q", tt.name, e.Error.Fields, tt.field)
		}
	}

	// Purge a full URL; it is reduced to path and query.
	var p struct {
		ID      int64  `json:"id"`
		Kind    string `json:"kind"`
		Pattern string `json:"pattern"`
	}
	if status := api.call("POST", id+"/purge", `{"kind":"url","pattern":"https://`+host+`/a?b=1"}`, &p); status != http.StatusCreated {
		t.Fatalf("purge: status %d", status)
	}
	if p.Kind != "url" || p.Pattern != "/a?b=1" {
		t.Errorf("purge = %+v", p)
	}
	var purges struct {
		Purges []apiPurge `json:"purges"`
	}
	if status := api.call("GET", id+"/purges", "", &purges); status != http.StatusOK || len(purges.Purges) != 1 || purges.Purges[0].ID != p.ID {
		t.Errorf("list purges: status %d, %+v", status, purges)
	}

	var stats struct {
		StepSeconds int               `json:"step_seconds"`
		Series      []json.RawMessage `json:"series"`
	}
	if status := api.call("GET", id+"/stats?hours=24", "", &stats); status != http.StatusOK || stats.StepSeconds != 1800 || len(stats.Series) < 47 {
		t.Errorf("stats: status %d, step %d, %d buckets; want 200, 1800, 48", status, stats.StepSeconds, len(stats.Series))
	}

	if status := api.call("GET", "/nodes", "", nil); status != http.StatusOK {
		t.Errorf("nodes: status %d", status)
	}

	// Delete.
	if status := api.call("DELETE", id, "", nil); status != http.StatusNoContent {
		t.Errorf("delete: status %d, want 204", status)
	}
	if status := api.call("GET", id, "", nil); status != http.StatusNotFound {
		t.Errorf("get after delete: status %d, want 404", status)
	}
}
