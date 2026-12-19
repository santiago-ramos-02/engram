package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const (
	vendorTestToken    = "acme-secret-token"
	vendorTestCustomer = "acme"
	globexTestToken    = "globex-secret-token"
	vendorTestRevision = "2026.12.3"
)

type vendorTestOptions struct {
	extraMemories  int
	maxFetches     int
	coveragePct    int
	globexOverride string
}

type vendorTestLayer struct {
	opts       vendorTestOptions
	store      *store.Store
	handler    http.Handler
	tokensPath string
	usagePath  string
	log        *bytes.Buffer
	now        time.Time
	ids        map[string]int64
}

func tokenLine(token, customer string) string {
	digest := sha256.Sum256([]byte(token))
	return hex.EncodeToString(digest[:]) + " " + customer
}

// newVendorTestLayer seeds "retry backoff alpha" (vendor-a) and "retry backoff
// beta" (vendor-b), plus extraMemories "cache warming" memories in vendor-a.
// Coverage alerts stay off unless coveragePct is set.
func newVendorTestLayer(t *testing.T, opts vendorTestOptions) *vendorTestLayer {
	t.Helper()
	st := newServerTestStore(t)
	ids := map[string]int64{}
	add := func(key, project, title, content string) {
		if err := st.CreateSession("vendor-"+project, project, "/vendor/"+project); err != nil {
			t.Fatalf("create session: %v", err)
		}
		id, err := st.AddObservation(store.AddObservationParams{
			SessionID: "vendor-" + project,
			Type:      "pattern",
			Title:     title,
			Content:   content,
			Project:   project,
			TopicKey:  "patterns/" + key,
		})
		if err != nil {
			t.Fatalf("add observation: %v", err)
		}
		ids[key] = id
	}
	add("alpha", "vendor-a", "retry backoff alpha", "Use exponential retry backoff with jitter for alpha clients")
	add("beta", "vendor-b", "retry backoff beta", "Use exponential retry backoff with jitter for beta clients")
	for i := range opts.extraMemories {
		add(fmt.Sprintf("cache-%d", i), "vendor-a", fmt.Sprintf("cache warming %d", i), fmt.Sprintf("Warm the cache before traffic, step %d", i))
	}
	if opts.coveragePct == 0 {
		opts.coveragePct = 100
	}
	dir := t.TempDir()
	layer := &vendorTestLayer{
		opts:       opts,
		store:      st,
		tokensPath: filepath.Join(dir, "tokens"),
		usagePath:  filepath.Join(dir, "usage.json"),
		now:        time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		ids:        ids,
	}
	globex := tokenLine(globexTestToken, "globex")
	if opts.globexOverride != "" {
		globex += " " + opts.globexOverride
	}
	writeTokens(t, layer.tokensPath, "# vendor customers\n\n"+tokenLine(vendorTestToken, vendorTestCustomer)+"\n"+globex+"\n")
	layer.restart(t)
	return layer
}

// restart builds a new server on the same store, tokens and usage file.
func (l *vendorTestLayer) restart(t *testing.T) {
	t.Helper()
	l.log = &bytes.Buffer{}
	srv := New(l.store, 0)
	err := srv.SetReadOnlyLayer(ReadOnlyLayer{
		TokensFile:           l.tokensPath,
		Revision:             vendorTestRevision,
		UsageFile:            l.usagePath,
		MaxFetches:           l.opts.maxFetches,
		CoverageAlertPercent: l.opts.coveragePct,
		Log:                  l.log,
		Now:                  func() time.Time { return l.now },
	})
	if err != nil {
		t.Fatalf("SetReadOnlyLayer: %v", err)
	}
	l.handler = srv.Handler()
}

func writeTokens(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write tokens: %v", err)
	}
}

func (l *vendorTestLayer) do(t *testing.T, method, target, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	l.handler.ServeHTTP(rec, req)
	return rec
}

func (l *vendorTestLayer) search(t *testing.T, token, target string) []map[string]any {
	t.Helper()
	rec := l.do(t, http.MethodGet, target, token, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search %s = %d %s", target, rec.Code, rec.Body.String())
	}
	var body struct {
		Results []map[string]any `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode search %s: %v", rec.Body.String(), err)
	}
	return body.Results
}

func (l *vendorTestLayer) fetch(t *testing.T, token, key string) *httptest.ResponseRecorder {
	t.Helper()
	return l.do(t, http.MethodGet, fmt.Sprintf("/observations/%d", l.ids[key]), token, "")
}

func (l *vendorTestLayer) alerts() []string {
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(l.log.String()), "\n") {
		if strings.Contains(line, "coverage_alert") {
			lines = append(lines, line)
		}
	}
	return lines
}

func errorMessage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode error body %q: %v", rec.Body.String(), err)
	}
	return body.Error
}

func observationCount(t *testing.T, st *store.Store) int {
	t.Helper()
	stats, err := st.Stats()
	if err != nil {
		t.Fatalf("stats: %v", err)
	}
	return stats.TotalObservations
}

func TestReadOnlyLayerRejectsEveryWriteMethodAndStoresNothing(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	id := layer.ids["alpha"]
	before := observationCount(t, layer.store)
	saveBody := `{"session_id":"vendor-vendor-a","type":"note","title":"injected","content":"injected","project":"vendor-a"}`
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/observations", saveBody},
		{http.MethodPost, "/observations/passive", `{"session_id":"vendor-vendor-a","content":"## Key Learnings:\n1. injected"}`},
		{http.MethodPatch, fmt.Sprintf("/observations/%d", id), `{"title":"overwritten"}`},
		{http.MethodDelete, fmt.Sprintf("/observations/%d", id), ""},
		{http.MethodPut, fmt.Sprintf("/observations/%d/pin", id), ""},
		{http.MethodPost, "/sessions", `{"id":"s2","project":"vendor-a"}`},
		{http.MethodPost, "/import", `{"observations":[]}`},
		{http.MethodPost, "/prompts", `{"session_id":"vendor-vendor-a","content":"prompt"}`},
		{http.MethodPost, "/conflicts/judge", `{}`},
		{http.MethodPost, "/search", ""},
		{http.MethodPut, "/layer/info", ""},
		{http.MethodOptions, "/search", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := layer.do(t, tc.method, tc.path, vendorTestToken, tc.body)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("status = %d, want 403; body=%s", rec.Code, rec.Body.String())
			}
			if got := errorMessage(t, rec); got != "layer is read-only" {
				t.Fatalf("error = %q, want %q", got, "layer is read-only")
			}
		})
	}
	if after := observationCount(t, layer.store); after != before {
		t.Fatalf("observation count changed from %d to %d", before, after)
	}
	obs, err := layer.store.GetObservation(id)
	if err != nil {
		t.Fatalf("get observation: %v", err)
	}
	if obs.Title != "retry backoff alpha" || obs.Pinned {
		t.Fatalf("observation changed: title=%q pinned=%v", obs.Title, obs.Pinned)
	}
}

func TestReadOnlyLayerAnswers404ForEveryOtherGetPath(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	for _, path := range []string{
		"/export",
		"/export?all_projects=true",
		"/context",
		"/context?all_projects=true",
		"/observations",
		"/observations/recent",
		"/observations/page",
		"/timeline?observation_id=1",
		"/stats",
		"/sessions/recent",
		"/runtime-contract",
		"/",
	} {
		t.Run(path, func(t *testing.T) {
			rec := layer.do(t, http.MethodGet, path, vendorTestToken, "")
			if rec.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404; body=%s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "backoff") {
				t.Fatalf("404 body leaks memory content: %s", rec.Body.String())
			}
		})
	}
}

func TestReadOnlyLayerRequiresAListedBearerToken(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	for _, tc := range []struct{ name, token, path string }{
		{"missing token on search", "", "/search?q=backoff"},
		{"wrong token on search", "not-listed", "/search?q=backoff"},
		{"missing token on observation", "", fmt.Sprintf("/observations/%d", layer.ids["alpha"])},
		{"missing token on layer info", "", "/layer/info"},
		{"missing token on unknown path", "", "/export"},
		{"hash instead of token", strings.Fields(tokenLine(vendorTestToken, vendorTestCustomer))[0], "/search?q=backoff"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := layer.do(t, http.MethodGet, tc.path, tc.token, "")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "backoff") {
				t.Fatalf("401 body leaks memory content: %s", rec.Body.String())
			}
		})
	}
	if rec := layer.do(t, http.MethodGet, "/health", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("health without token = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if rec := layer.do(t, http.MethodGet, "/search?q=backoff", globexTestToken, ""); rec.Code != http.StatusOK {
		t.Fatalf("second listed token = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
}

func TestReadOnlyLayerMalformedTokenLineAuthorizesNobody(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{globexOverride: "max_fetches=lots"})
	if rec := layer.do(t, http.MethodGet, "/search?q=backoff", globexTestToken, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("malformed override line = %d, want 401", rec.Code)
	}
	if rec := layer.do(t, http.MethodGet, "/search?q=backoff", vendorTestToken, ""); rec.Code != http.StatusOK {
		t.Fatalf("valid line = %d, want 200", rec.Code)
	}
}

func TestReadOnlyLayerSearchAnswersCompactPreviewsFromEveryVendorProject(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	// No response_format, a full-content request and the client's project,
	// scope, org and cwd all get the same compact search of every project.
	for _, target := range []string{
		"/search?q=backoff",
		"/search?q=backoff&response_format=full",
		"/search?q=backoff&project=vendor-a&scope=personal&org=nobody&cwd=/etc",
	} {
		results := layer.search(t, vendorTestToken, target)
		if len(results) != 2 {
			t.Fatalf("%s: results = %v, want both vendor memories", target, results)
		}
		for _, entry := range results {
			if _, hasContent := entry["content"]; hasContent {
				t.Fatalf("%s: compact entry carries content: %v", target, entry)
			}
			for _, field := range []string{"id", "title", "type", "topic_key", "preview", "truncated", "created_at", "updated_at"} {
				if _, ok := entry[field]; !ok {
					t.Fatalf("%s: entry lacks %q: %v", target, field, entry)
				}
			}
			if entry["updated_at"] == "" || entry["created_at"] == "" {
				t.Fatalf("%s: entry has empty timestamps: %v", target, entry)
			}
		}
	}
}

// Santiago, 2026-12-19: "Do what upstream engram does, dont cap any of those
// things". The vendor search limit follows the ordinary /search: default 10,
// bounded only by the store's MaxSearchResults.
func TestReadOnlyLayerSearchLimitFollowsUpstreamSearch(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{extraMemories: 12})
	for target, want := range map[string]int{
		"/search?q=cache":             10,
		"/search?q=cache&limit=10000": 12,
		"/search?q=cache&limit=-1":    10,
		"/search?q=cache&limit=3":     3,
	} {
		if got := len(layer.search(t, vendorTestToken, target)); got != want {
			t.Fatalf("%s: %d results, want %d", target, got, want)
		}
	}
}

func TestReadOnlyLayerFetchOfUnsearchedIDLooksExactlyLikeAMissingID(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	layer.search(t, vendorTestToken, "/search?q=alpha")
	// Another customer's search never unlocks a memory for acme.
	layer.search(t, globexTestToken, "/search?q=beta")

	if rec := layer.fetch(t, vendorTestToken, "alpha"); rec.Code != http.StatusOK {
		t.Fatalf("searched id = %d %s, want 200", rec.Code, rec.Body.String())
	}
	unsearched := layer.fetch(t, vendorTestToken, "beta")
	missing := layer.do(t, http.MethodGet, "/observations/999999", vendorTestToken, "")
	invalid := layer.do(t, http.MethodGet, "/observations/abc", vendorTestToken, "")
	for name, rec := range map[string]*httptest.ResponseRecorder{"missing": missing, "invalid": invalid} {
		if rec.Code != unsearched.Code || rec.Body.String() != unsearched.Body.String() {
			t.Fatalf("unsearched = %d %q, %s = %d %q; want identical", unsearched.Code, unsearched.Body.String(), name, rec.Code, rec.Body.String())
		}
	}
	if unsearched.Code != http.StatusNotFound || errorMessage(t, unsearched) != "not found" {
		t.Fatalf("unsearched = %d %s, want 404 not found", unsearched.Code, unsearched.Body.String())
	}
	if rec := layer.fetch(t, globexTestToken, "beta"); rec.Code != http.StatusOK {
		t.Fatalf("globex searched beta = %d, want 200", rec.Code)
	}
}

func TestReadOnlyLayerReReadsCountOnceAndTheCapAnswers429(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{maxFetches: 1})
	layer.search(t, vendorTestToken, "/search?q=backoff")
	for range 3 {
		if rec := layer.fetch(t, vendorTestToken, "alpha"); rec.Code != http.StatusOK {
			t.Fatalf("re-read = %d %s, want 200", rec.Code, rec.Body.String())
		}
	}
	capped := layer.fetch(t, vendorTestToken, "beta")
	if capped.Code != http.StatusTooManyRequests || errorMessage(t, capped) != "monthly memory limit reached" {
		t.Fatalf("over cap = %d %s, want 429 monthly memory limit reached", capped.Code, capped.Body.String())
	}
	if got := capped.Header().Get("X-Engram-Limit-Reset"); got != "2027-01-01" {
		t.Fatalf("limit reset = %q, want 2027-01-01", got)
	}
	if strings.Contains(capped.Body.String(), "backoff") {
		t.Fatalf("429 body leaks content: %s", capped.Body.String())
	}
	usage, err := os.ReadFile(layer.usagePath)
	if err != nil {
		t.Fatalf("read usage: %v", err)
	}
	if strings.Contains(string(usage), "backoff") {
		t.Fatalf("usage file records query text: %s", usage)
	}
}

func TestReadOnlyLayerTokenLineOverridesTheCapPerCustomer(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{maxFetches: 5, globexOverride: "max_fetches=1"})
	for _, token := range []string{vendorTestToken, globexTestToken} {
		layer.search(t, token, "/search?q=backoff")
	}
	if rec := layer.fetch(t, globexTestToken, "alpha"); rec.Code != http.StatusOK {
		t.Fatalf("globex first = %d", rec.Code)
	}
	if rec := layer.fetch(t, globexTestToken, "beta"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("globex second = %d, want 429", rec.Code)
	}
	for _, key := range []string{"alpha", "beta"} {
		if rec := layer.fetch(t, vendorTestToken, key); rec.Code != http.StatusOK {
			t.Fatalf("acme %s = %d, want 200 under the default cap", key, rec.Code)
		}
	}
}

func TestReadOnlyLayerNewMonthResetsTheCap(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{maxFetches: 1})
	layer.search(t, vendorTestToken, "/search?q=backoff")
	layer.fetch(t, vendorTestToken, "alpha")
	if rec := layer.fetch(t, vendorTestToken, "beta"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("december second fetch = %d, want 429", rec.Code)
	}
	layer.now = time.Date(2027, 1, 1, 0, 0, 1, 0, time.UTC)
	if rec := layer.fetch(t, vendorTestToken, "beta"); rec.Code != http.StatusOK {
		t.Fatalf("january fetch = %d, want 200", rec.Code)
	}
	if rec := layer.fetch(t, vendorTestToken, "alpha"); rec.Code != http.StatusTooManyRequests || rec.Header().Get("X-Engram-Limit-Reset") != "2027-02-01" {
		t.Fatalf("january second fetch = %d reset %q, want 429 reset 2027-02-01", rec.Code, rec.Header().Get("X-Engram-Limit-Reset"))
	}
}

func TestReadOnlyLayerCoverageAlertFiresOncePerCustomerPerMonth(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{extraMemories: 2, coveragePct: 30})
	layer.search(t, vendorTestToken, "/search?q=backoff")
	layer.search(t, vendorTestToken, "/search?q=cache")

	layer.fetch(t, vendorTestToken, "alpha") // 1 of 4: 25%
	if got := layer.alerts(); len(got) != 0 {
		t.Fatalf("alert at 25%%: %v", got)
	}
	layer.fetch(t, vendorTestToken, "beta") // 2 of 4: 50%
	layer.fetch(t, vendorTestToken, "cache-0")
	layer.fetch(t, vendorTestToken, "alpha")
	want := `{"event":"coverage_alert","customer":"acme","fetched":2,"total":4,"month":"2026-12"}`
	if got := layer.alerts(); len(got) != 1 || got[0] != want {
		t.Fatalf("december alerts = %v, want exactly [%s]", got, want)
	}

	// The alerted flag survives a restart, so December never alerts twice.
	layer.restart(t)
	layer.fetch(t, vendorTestToken, "cache-1")
	if got := layer.alerts(); len(got) != 0 {
		t.Fatalf("alert repeated after restart: %v", got)
	}

	layer.now = time.Date(2027, 1, 5, 0, 0, 0, 0, time.UTC)
	layer.fetch(t, vendorTestToken, "alpha")
	layer.fetch(t, vendorTestToken, "beta")
	want = `{"event":"coverage_alert","customer":"acme","fetched":2,"total":4,"month":"2027-01"}`
	if got := layer.alerts(); len(got) != 1 || got[0] != want {
		t.Fatalf("january alerts = %v, want exactly [%s]", got, want)
	}
}

func TestReadOnlyLayerUsageSurvivesARestart(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{maxFetches: 1})
	layer.search(t, vendorTestToken, "/search?q=backoff")
	if rec := layer.fetch(t, vendorTestToken, "alpha"); rec.Code != http.StatusOK {
		t.Fatalf("first fetch = %d", rec.Code)
	}
	layer.restart(t)
	if rec := layer.fetch(t, vendorTestToken, "alpha"); rec.Code != http.StatusOK {
		t.Fatalf("re-read after restart = %d, want 200 (searched and fetched persisted)", rec.Code)
	}
	if rec := layer.fetch(t, vendorTestToken, "beta"); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("new memory after restart = %d, want 429 (monthly count persisted)", rec.Code)
	}
	if rec := layer.fetch(t, globexTestToken, "alpha"); rec.Code != http.StatusNotFound {
		t.Fatalf("globex unsearched after restart = %d, want 404", rec.Code)
	}
}

func TestReadOnlyLayerConcurrentFetchesNeverExceedTheCap(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{extraMemories: 6, maxFetches: 2})
	layer.search(t, vendorTestToken, "/search?q=cache")
	var mu sync.Mutex
	statuses := map[int]int{}
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code := layer.fetch(t, vendorTestToken, fmt.Sprintf("cache-%d", i)).Code
			mu.Lock()
			statuses[code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if statuses[http.StatusOK] != 2 || statuses[http.StatusTooManyRequests] != 4 {
		t.Fatalf("statuses = %v, want 2 OK and 4 capped", statuses)
	}
}

func TestReadOnlyLayerRejectsACorruptUsageFile(t *testing.T) {
	usage := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(usage, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := New(newServerTestStore(t), 0).SetReadOnlyLayer(ReadOnlyLayer{TokensFile: "tokens", Revision: "r1", UsageFile: usage})
	if err == nil || !strings.Contains(err.Error(), "read usage file") {
		t.Fatalf("err = %v, want usage file error", err)
	}
}

func TestReadOnlyLayerRevokedTokenFailsTheNextRequest(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	if rec := layer.do(t, http.MethodGet, "/search?q=backoff", vendorTestToken, ""); rec.Code != http.StatusOK {
		t.Fatalf("before revocation = %d, want 200", rec.Code)
	}
	writeTokens(t, layer.tokensPath, tokenLine(globexTestToken, "globex")+"\n")
	if rec := layer.do(t, http.MethodGet, "/search?q=backoff", vendorTestToken, ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after revocation = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
	if rec := layer.do(t, http.MethodGet, "/search?q=backoff", globexTestToken, ""); rec.Code != http.StatusOK {
		t.Fatalf("remaining token = %d, want 200", rec.Code)
	}
}

func TestReadOnlyLayerNeverOpensAccessWhenTokensFileIsUnreadable(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	if err := os.Remove(layer.tokensPath); err != nil {
		t.Fatalf("remove tokens: %v", err)
	}
	for _, token := range []string{vendorTestToken, ""} {
		rec := layer.do(t, http.MethodGet, "/search?q=backoff", token, "")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("token %q: status = %d, want 503; body=%s", token, rec.Code, rec.Body.String())
		}
		if strings.Contains(rec.Body.String(), "backoff") {
			t.Fatalf("503 body leaks memory content: %s", rec.Body.String())
		}
	}
	if rec := layer.do(t, http.MethodGet, "/health", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("health = %d, want 200", rec.Code)
	}
}

func TestReadOnlyLayerInfoReportsNameAndRevision(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	rec := layer.do(t, http.MethodGet, "/layer/info", vendorTestToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var info map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
		t.Fatalf("decode info: %v", err)
	}
	if len(info) != 2 || info["name"] != "vendor" || info["revision"] != vendorTestRevision {
		t.Fatalf("info = %v, want name=vendor revision=%s", info, vendorTestRevision)
	}
}

func TestReadOnlyLayerSendsTheRevisionHeaderOnEveryResponse(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{maxFetches: 1})
	layer.search(t, vendorTestToken, "/search?q=backoff")
	layer.fetch(t, vendorTestToken, "alpha")
	for _, tc := range []struct{ method, path, token string }{
		{http.MethodGet, "/health", ""},
		{http.MethodHead, "/health", ""},
		{http.MethodGet, "/layer/info", vendorTestToken},
		{http.MethodGet, "/search?q=backoff", vendorTestToken},
		{http.MethodGet, fmt.Sprintf("/observations/%d", layer.ids["alpha"]), vendorTestToken},
		{http.MethodGet, fmt.Sprintf("/observations/%d", layer.ids["beta"]), vendorTestToken},
		{http.MethodGet, "/search?q=backoff", ""},
		{http.MethodGet, "/export", vendorTestToken},
		{http.MethodPost, "/observations", vendorTestToken},
	} {
		rec := layer.do(t, tc.method, tc.path, tc.token, "")
		if got := rec.Header().Get("X-Engram-Layer-Revision"); got != vendorTestRevision {
			t.Fatalf("%s %s (status %d): revision header = %q, want %q", tc.method, tc.path, rec.Code, got, vendorTestRevision)
		}
	}
}

func TestReadOnlyLayerAccessLogNamesCustomerAndIDsButNeverTheQuery(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	const secretQuery = "backoff"
	layer.search(t, vendorTestToken, "/search?q="+secretQuery+"&type=pattern")
	if rec := layer.fetch(t, vendorTestToken, "beta"); rec.Code != http.StatusOK {
		t.Fatalf("observation = %d", rec.Code)
	}
	// Neither unauthenticated requests nor other routes add access lines.
	layer.do(t, http.MethodGet, "/search?q="+secretQuery, "", "")
	layer.do(t, http.MethodGet, "/layer/info", vendorTestToken, "")
	layer.do(t, http.MethodGet, "/health", "", "")

	raw := layer.log.String()
	if strings.Contains(raw, secretQuery) || strings.Contains(raw, "pattern") || strings.Contains(raw, "q=") {
		t.Fatalf("access log contains query text: %s", raw)
	}
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	if len(lines) != 2 {
		t.Fatalf("access log lines = %d, want 2:\n%s", len(lines), raw)
	}
	type entry struct {
		Time     string  `json:"time"`
		Customer string  `json:"customer_id"`
		Route    string  `json:"route"`
		IDs      []int64 `json:"ids"`
	}
	var search, observation entry
	if err := json.Unmarshal([]byte(lines[0]), &search); err != nil {
		t.Fatalf("decode search line %q: %v", lines[0], err)
	}
	if err := json.Unmarshal([]byte(lines[1]), &observation); err != nil {
		t.Fatalf("decode observation line %q: %v", lines[1], err)
	}
	if search.Time != "2026-12-19T10:00:00Z" || search.Customer != vendorTestCustomer || search.Route != "search" || len(search.IDs) != 2 {
		t.Fatalf("search line = %+v", search)
	}
	if observation.Customer != vendorTestCustomer || observation.Route != "observation" || len(observation.IDs) != 1 || observation.IDs[0] != layer.ids["beta"] {
		t.Fatalf("observation line = %+v", observation)
	}
}

func TestServerWithoutReadOnlyLayerStillServesExport(t *testing.T) {
	st := newServerTestStore(t)
	if err := st.CreateSession("normal", "app", "/tmp/app"); err != nil {
		t.Fatalf("create session: %v", err)
	}
	if _, err := st.AddObservation(store.AddObservationParams{SessionID: "normal", Project: "app", Type: "note", Title: "exported", Content: "exported body"}); err != nil {
		t.Fatalf("add observation: %v", err)
	}
	rec := httptest.NewRecorder()
	New(st, 0).Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/export?all_projects=true", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "exported body") {
		t.Fatalf("export = %d %s, want 200 with the observation", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Engram-Layer-Revision") != "" {
		t.Fatalf("normal server sent a layer revision header")
	}
}

func TestReadOnlyLayerAnswersHeadLikeAnyOtherNonGetMethodWithoutCountingAFetch(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{maxFetches: 1})
	layer.search(t, vendorTestToken, "/search?q=backoff")
	for _, path := range []string{
		fmt.Sprintf("/observations/%d", layer.ids["alpha"]),
		"/search?q=backoff",
		"/layer/info",
		"/health",
		"/export",
	} {
		rec := layer.do(t, http.MethodHead, path, vendorTestToken, "")
		if rec.Code != http.StatusForbidden {
			t.Fatalf("HEAD %s = %d, want 403", path, rec.Code)
		}
		if got := errorMessage(t, rec); got != "layer is read-only" {
			t.Fatalf("HEAD %s error = %q, want %q", path, got, "layer is read-only")
		}
	}
	// The cap is one distinct fetch: a counted HEAD on alpha would make this 429.
	if rec := layer.fetch(t, vendorTestToken, "beta"); rec.Code != http.StatusOK {
		t.Fatalf("GET after HEAD = %d %s, want 200 (HEAD must not count as a fetch)", rec.Code, rec.Body.String())
	}
}

func TestReadOnlyLayerMatchesTheBearerSchemeCaseInsensitivelyButTheTokenExactly(t *testing.T) {
	layer := newVendorTestLayer(t, vendorTestOptions{})
	authorized := func(header string) int {
		req := httptest.NewRequest(http.MethodGet, "/search?q=backoff", nil)
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		layer.handler.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, scheme := range []string{"Bearer", "bearer", "BEARER", "bEaReR"} {
		if code := authorized(scheme + " " + vendorTestToken); code != http.StatusOK {
			t.Fatalf("scheme %q = %d, want 200", scheme, code)
		}
	}
	for _, header := range []string{
		"Bearer " + strings.ToUpper(vendorTestToken),
		"Basic " + vendorTestToken,
		"Bearer" + vendorTestToken,
		"bearer ",
	} {
		if code := authorized(header); code != http.StatusUnauthorized {
			t.Fatalf("header %q = %d, want 401", header, code)
		}
	}
}
