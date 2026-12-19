// Package layers reads memories from a read-only vendor server layered on top
// of the local Engram store. The vendor layer is configured in layers.json in
// the Engram data directory; without that file nothing here runs.
package layers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// FileName is the layers configuration file inside the Engram data directory.
const FileName = "layers.json"

// DefaultTimeout bounds every vendor request when layers.json sets no timeout_ms.
const DefaultTimeout = 3000 * time.Millisecond

// RevisionHeader carries the vendor server's --revision on every response.
const RevisionHeader = "X-Engram-Layer-Revision"

// maxResponseBytes caps a vendor response so a misbehaving server cannot
// exhaust the client's memory.
const maxResponseBytes = 8 << 20

// ErrNotFound reports a vendor observation the server does not hold, or one
// this customer never received from a search (S17).
var ErrNotFound = errors.New("not found")

// ErrLimitReached reports the vendor's monthly fetch cap (S19, HTTP 429).
var ErrLimitReached = errors.New("monthly memory limit reached")

// Vendor is a configured vendor layer. A Vendor whose configuration is broken
// still exists: every request returns the configuration problem, so a bad
// layers.json surfaces as "vendor unavailable" instead of stopping engram mcp.
type Vendor struct {
	baseURL *url.URL
	token   string
	timeout time.Duration
	client  *http.Client
	problem error
}

type fileFormat struct {
	Vendor *struct {
		URL       string `json:"url"`
		TokenEnv  string `json:"token_env"`
		TimeoutMS *int   `json:"timeout_ms"`
	} `json:"vendor"`
}

// Load reads layers.json from dataDir. It returns nil when the file is absent
// or configures no vendor, which keeps every tool exactly as it was.
func Load(dataDir string) *Vendor {
	return LoadWithEnv(dataDir, os.LookupEnv)
}

// LoadWithEnv is Load with an explicit environment lookup for the token.
func LoadWithEnv(dataDir string, lookupEnv func(string) (string, bool)) *Vendor {
	raw, err := os.ReadFile(filepath.Join(dataDir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return &Vendor{problem: fmt.Errorf("cannot read %s: %w", FileName, err)}
	}
	var file fileFormat
	if err := json.Unmarshal(raw, &file); err != nil {
		return &Vendor{problem: fmt.Errorf("invalid %s: %w", FileName, err)}
	}
	if file.Vendor == nil {
		return nil
	}
	cfg := file.Vendor

	timeout := DefaultTimeout
	if cfg.TimeoutMS != nil {
		if *cfg.TimeoutMS <= 0 {
			return &Vendor{problem: fmt.Errorf("invalid %s: timeout_ms must be positive", FileName)}
		}
		timeout = time.Duration(*cfg.TimeoutMS) * time.Millisecond
	}
	v := &Vendor{timeout: timeout}

	base, err := url.Parse(strings.TrimSpace(cfg.URL))
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		v.problem = fmt.Errorf("invalid vendor url %q: it must be an absolute http or https URL", cfg.URL)
		return v
	}
	// Plain http would send the bearer token and the customer's queries in
	// the clear, so it is allowed only to a server on this machine.
	if base.Scheme == "http" && !isLoopbackHost(base.Hostname()) {
		v.problem = errors.New("vendor url must use https")
		return v
	}
	base.Path = strings.TrimRight(base.Path, "/")
	base.RawQuery, base.Fragment = "", ""

	if strings.TrimSpace(cfg.TokenEnv) == "" {
		v.problem = fmt.Errorf("invalid %s: vendor token_env is required", FileName)
		return v
	}
	token, ok := lookupEnv(cfg.TokenEnv)
	if !ok || strings.TrimSpace(token) == "" {
		v.problem = fmt.Errorf("token variable %s is not set", cfg.TokenEnv)
		return v
	}

	v.baseURL = base
	v.token = strings.TrimSpace(token)
	v.client = &http.Client{
		Timeout: timeout,
		// A redirect could carry the token and the query to another server;
		// the 3xx is reported as a failure instead.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return v
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Timeout is the deadline applied to each vendor request.
func (v *Vendor) Timeout() time.Duration { return v.timeout }

// SearchOptions are the client filters that apply to the vendor query. The
// client's project, scope and org never reach the vendor, which searches all
// of its projects.
type SearchOptions struct {
	Type      string
	MatchMode string
	Limit     int
}

// SearchEntry is one vendor search result. A read-only server answers
// /search with compact entries only (S17): a bounded preview, never content,
// plus created_at and updated_at so overrides can be flagged stale (S12).
// Vendor relations are ignored: they name vendor IDs as plain numbers.
type SearchEntry struct {
	ID          int64   `json:"id"`
	SyncID      string  `json:"sync_id"`
	Title       string  `json:"title"`
	Type        string  `json:"type"`
	State       string  `json:"state"`
	Scope       string  `json:"scope"`
	Preview     string  `json:"preview"`
	Truncated   bool    `json:"truncated"`
	Project     *string `json:"project,omitempty"`
	TopicKey    *string `json:"topic_key,omitempty"`
	Org         *string `json:"org,omitempty"`
	ReviewAfter *string `json:"review_after,omitempty"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
}

// Page is one vendor search: results in the vendor's rank order and the
// revision the server reported.
type Page struct {
	Revision string
	Results  []SearchEntry
}

// Search queries the vendor server's /search endpoint.
func (v *Vendor) Search(ctx context.Context, query string, opts SearchOptions) (Page, error) {
	params := url.Values{"q": {query}, "all_projects": {"true"}}
	if opts.Limit > 0 {
		params.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.Type != "" {
		params.Set("type", opts.Type)
	}
	if opts.MatchMode != "" {
		params.Set("match_mode", opts.MatchMode)
	}
	var envelope struct {
		Results []SearchEntry `json:"results"`
	}
	revision, err := v.get(ctx, "/search", params, &envelope)
	if err != nil {
		return Page{}, err
	}
	return Page{Revision: revision, Results: envelope.Results}, nil
}

// Observation fetches one vendor memory and the revision that served it.
func (v *Vendor) Observation(ctx context.Context, id int64) (store.Observation, string, error) {
	var obs store.Observation
	revision, err := v.get(ctx, "/observations/"+strconv.FormatInt(id, 10), nil, &obs)
	return obs, revision, err
}

func (v *Vendor) get(ctx context.Context, path string, params url.Values, out any) (string, error) {
	if v.problem != nil {
		return "", v.problem
	}
	ctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()

	target := *v.baseURL
	target.Path += path
	target.RawQuery = params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+v.token)
	req.Header.Set("Accept", "application/json")

	resp, err := v.client.Do(req)
	if err != nil {
		return "", v.describe(err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", ErrNotFound
	case resp.StatusCode == http.StatusTooManyRequests:
		return "", ErrLimitReached
	case resp.StatusCode != http.StatusOK:
		return "", fmt.Errorf("vendor server answered HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(out); err != nil {
		return "", v.describe(fmt.Errorf("invalid vendor response: %w", err))
	}
	return strings.TrimSpace(resp.Header.Get(RevisionHeader)), nil
}

// describe turns transport errors into reasons an agent can read. url.Error
// is unwrapped because its message repeats the request URL, which holds the
// query text.
func (v *Vendor) describe(err error) error {
	var urlErr *url.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &urlErr) && urlErr.Timeout()) {
		return fmt.Errorf("timed out after %dms", v.timeout.Milliseconds())
	}
	if urlErr != nil {
		return urlErr.Err
	}
	return err
}
