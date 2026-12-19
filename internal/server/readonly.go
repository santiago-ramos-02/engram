package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/agentops"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

const (
	// LayerRevisionHeader carries the vendor revision on every read-only
	// response, so a client labels results without an extra request.
	LayerRevisionHeader = "X-Engram-Layer-Revision"
	// LimitResetHeader names the UTC day a customer's monthly fetch cap resets.
	LimitResetHeader = "X-Engram-Limit-Reset"

	DefaultMaxFetches           = 50
	DefaultCoverageAlertPercent = 30
	// A vendor search returns previews only and at most this many, so search
	// cannot stand in for fetching full memories.
	maxVendorSearchLimit = 10
)

// ReadOnlyLayer configures `engram serve --read-only`: the vendor layer that
// customers query live but can never write to or collect whole.
type ReadOnlyLayer struct {
	// TokensFile holds one `<sha256 hex of the token> <customer id>
	// [max_fetches=<n>]` per line, with `#` comment lines. It is re-read on
	// every request so removing a line revokes that token immediately.
	TokensFile string
	Revision   string
	// UsageFile persists, per customer, the IDs search returned and the
	// distinct memories fetched per UTC month. It lives outside the data
	// directory so the store format never changes.
	UsageFile string
	// MaxFetches caps distinct fetched memories per customer per month;
	// zero means DefaultMaxFetches.
	MaxFetches int
	// CoverageAlertPercent of the held memories fetched in a month triggers
	// one coverage alert; zero means DefaultCoverageAlertPercent.
	CoverageAlertPercent int
	// Log receives the access and coverage-alert JSON lines (stderr in
	// production). Neither ever carries query text, because queries can hold
	// the customer's code and data.
	Log io.Writer
	// Now is the clock that decides the usage month; nil means time.Now.
	Now func() time.Time
}

// SetReadOnlyLayer replaces the full router with the vendor allowlist.
// Configure before Start; it fails when the usage file cannot be loaded.
func (s *Server) SetReadOnlyLayer(layer ReadOnlyLayer) error {
	if layer.MaxFetches == 0 {
		layer.MaxFetches = DefaultMaxFetches
	}
	if layer.CoverageAlertPercent == 0 {
		layer.CoverageAlertPercent = DefaultCoverageAlertPercent
	}
	if layer.Now == nil {
		layer.Now = time.Now
	}
	usage, err := loadUsageLedger(layer.UsageFile)
	if err != nil {
		return err
	}
	ro := &readOnlyServer{server: s, layer: layer, usage: usage}
	s.readOnly = ro.handler()
	return nil
}

type customerKey struct{}

type customer struct {
	id         string
	maxFetches int
}

type readOnlyServer struct {
	server *Server
	layer  ReadOnlyLayer
	usage  *usageLedger
	logMu  sync.Mutex
}

// The allowlist serves exactly four routes. Filtering the full router instead
// would risk exposing /export or /context, which hand over the whole corpus.
// It serves GET only: a "GET" mux pattern also matches HEAD, and a HEAD on
// /observations/{id} would otherwise count as a fetch.
func (ro *readOnlyServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", ro.server.handleHealth)
	mux.HandleFunc("GET /layer/info", ro.handleLayerInfo)
	mux.HandleFunc("GET /search", ro.handleSearch)
	mux.HandleFunc("GET /observations/{id}", ro.handleObservation)
	mux.HandleFunc("/", writeNotFound)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(LayerRevisionHeader, ro.layer.Revision)
		if r.Method != http.MethodGet {
			jsonError(w, http.StatusForbidden, "layer is read-only")
			return
		}
		if r.URL.Path != "/health" {
			c, ok := ro.authorize(w, r)
			if !ok {
				return
			}
			r = r.WithContext(context.WithValue(r.Context(), customerKey{}, c))
		}
		mux.ServeHTTP(w, r)
	})
}

// Unknown paths, missing IDs and IDs never searched by this customer all
// answer the same bytes, so IDs cannot be walked or probed.
func writeNotFound(w http.ResponseWriter, _ *http.Request) {
	jsonError(w, http.StatusNotFound, "not found")
}

func (ro *readOnlyServer) handleLayerInfo(w http.ResponseWriter, _ *http.Request) {
	jsonResponse(w, http.StatusOK, struct {
		Name     string `json:"name"`
		Revision string `json:"revision"`
	}{"vendor", ro.layer.Revision})
}

// authorize resolves the customer for the presented bearer token. An
// unreadable tokens file fails closed with 503, never open access.
func (ro *readOnlyServer) authorize(w http.ResponseWriter, r *http.Request) (customer, bool) {
	tokens, err := os.ReadFile(ro.layer.TokensFile)
	if err != nil {
		log.Printf("[engram] read-only layer: tokens file unreadable: %v", err)
		jsonError(w, http.StatusServiceUnavailable, "layer tokens unavailable")
		return customer{}, false
	}
	token, found := bearerToken(r.Header.Get("Authorization"))
	if !found {
		w.Header().Set("WWW-Authenticate", `Bearer realm="engram"`)
		jsonError(w, http.StatusUnauthorized, "authorization required")
		return customer{}, false
	}
	c, ok := matchToken(tokens, token, ro.layer.MaxFetches)
	if !ok {
		w.Header().Set("WWW-Authenticate", `Bearer realm="engram"`)
		jsonError(w, http.StatusUnauthorized, "invalid token")
		return customer{}, false
	}
	return c, true
}

// bearerToken matches the auth scheme case-insensitively, as RFC 7235
// requires; the token itself is compared exactly by matchToken.
func bearerToken(header string) (string, bool) {
	scheme, token, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return "", false
	}
	return token, true
}

// matchToken compares the token's digest against every listed digest in
// constant time. A malformed line authorizes nobody.
func matchToken(tokens []byte, token string, defaultMaxFetches int) (customer, bool) {
	digest := sha256.Sum256([]byte(token))
	var match customer
	found := false
	scanner := bufio.NewScanner(bytes.NewReader(tokens))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		c, listed, ok := parseTokenLine(line, defaultMaxFetches)
		if !ok {
			continue
		}
		if subtle.ConstantTimeCompare(listed, digest[:]) == 1 && !found {
			match, found = c, true
		}
	}
	return match, found
}

func parseTokenLine(line string, defaultMaxFetches int) (customer, []byte, bool) {
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return customer{}, nil, false
	}
	listed, err := hex.DecodeString(fields[0])
	if err != nil || len(listed) != sha256.Size {
		return customer{}, nil, false
	}
	c := customer{id: fields[1], maxFetches: defaultMaxFetches}
	for _, option := range fields[2:] {
		value, ok := strings.CutPrefix(option, "max_fetches=")
		if !ok {
			return customer{}, nil, false
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < 0 {
			return customer{}, nil, false
		}
		c.maxFetches = n
	}
	return c, listed, true
}

func requestCustomer(r *http.Request) customer {
	c, _ := r.Context().Value(customerKey{}).(customer)
	return c
}

// handleSearch always answers compact previews, capped at ten, whatever the
// client asks for: a full-content search would let a customer bypass the
// fetch cap. The client's project, scope, org and cwd never narrow a vendor
// search, and a cwd must never probe the vendor server's filesystem.
func (ro *readOnlyServer) handleSearch(w http.ResponseWriter, r *http.Request) {
	c := requestCustomer(r)
	params := r.URL.Query()
	query := params.Get("q")
	if query == "" {
		jsonError(w, http.StatusBadRequest, "q parameter is required")
		ro.writeAccess(c, "search", http.StatusBadRequest, nil)
		return
	}
	matchMode := params.Get("match_mode")
	if matchMode != "" && matchMode != "all" && matchMode != "any" {
		jsonError(w, http.StatusBadRequest, fmt.Sprintf("invalid match_mode %q: must be \"all\" or \"any\"", matchMode))
		ro.writeAccess(c, "search", http.StatusBadRequest, nil)
		return
	}
	limit := queryInt(r, "limit", maxVendorSearchLimit)
	if limit <= 0 || limit > maxVendorSearchLimit {
		limit = maxVendorSearchLimit
	}
	st := ro.server.store
	previews, relations, err := agentops.SearchPreviews(r.Context(), st, query, store.SearchOptions{Type: params.Get("type"), Limit: limit, MatchMode: matchMode})
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, store.ErrFTSQueryTooLarge) {
			status = http.StatusBadRequest
		}
		jsonError(w, status, err.Error())
		ro.writeAccess(c, "search", status, nil)
		return
	}
	entries := store.CompactSearchProjection(previews, relations)
	results := make([]map[string]any, 0, len(entries))
	ids := make([]int64, 0, len(entries))
	for i, entry := range entries {
		// Previews lack updated_at, which the client's stale-override flag
		// compares; a deleted-meanwhile memory drops out of the results.
		obs, err := st.GetObservation(previews[i].ID)
		if err != nil {
			continue
		}
		entry["created_at"] = obs.CreatedAt
		entry["updated_at"] = obs.UpdatedAt
		results = append(results, entry)
		ids = append(ids, obs.ID)
	}
	if err := ro.usage.recordSearched(c.id, ids); err != nil {
		log.Printf("[engram] read-only layer: usage file not written: %v", err)
		jsonError(w, http.StatusServiceUnavailable, "layer usage unavailable")
		ro.writeAccess(c, "search", http.StatusServiceUnavailable, nil)
		return
	}
	summary := fmt.Sprintf("Found %d memories.", len(results))
	if len(results) == 0 {
		summary = fmt.Sprintf("No memories found for: %q", query)
	}
	jsonResponse(w, http.StatusOK, map[string]any{"result": summary, "results": results})
	ro.writeAccess(c, "search", http.StatusOK, ids)
}

func (ro *readOnlyServer) handleObservation(w http.ResponseWriter, r *http.Request) {
	c := requestCustomer(r)
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeNotFound(w, r)
		ro.writeAccess(c, "observation", http.StatusNotFound, nil)
		return
	}
	now := ro.layer.Now().UTC()
	outcome := ro.usage.fetch(c, id, now, func() (*store.Observation, error) {
		return ro.server.store.GetObservation(id)
	}, func() (int, error) {
		stats, err := loadServerStats(ro.server.store, r.Context())
		if err != nil {
			return 0, err
		}
		return stats.TotalObservations, nil
	}, ro.layer.CoverageAlertPercent)

	switch {
	case outcome.err != nil:
		log.Printf("[engram] read-only layer: %v", outcome.err)
		jsonError(w, outcome.status, http.StatusText(outcome.status))
	case outcome.status == http.StatusNotFound:
		writeNotFound(w, r)
	case outcome.status == http.StatusTooManyRequests:
		w.Header().Set(LimitResetHeader, firstDayOfNextMonth(now))
		jsonError(w, http.StatusTooManyRequests, "monthly memory limit reached")
	default:
		if outcome.alert != nil {
			ro.writeLine(outcome.alert)
		}
		jsonResponse(w, http.StatusOK, outcome.observation)
		ro.writeAccess(c, "observation", http.StatusOK, []int64{id})
		return
	}
	ro.writeAccess(c, "observation", outcome.status, nil)
}

func firstDayOfNextMonth(now time.Time) string {
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
}

type accessEntry struct {
	Time       string  `json:"time"`
	CustomerID string  `json:"customer_id"`
	Route      string  `json:"route"`
	Status     int     `json:"status"`
	IDs        []int64 `json:"ids"`
}

// writeAccess records the customer and the returned IDs. It takes no request
// so no URL or query text can reach the log.
func (ro *readOnlyServer) writeAccess(c customer, route string, status int, ids []int64) {
	if ids == nil {
		ids = []int64{}
	}
	ro.writeLine(accessEntry{
		Time:       ro.layer.Now().UTC().Format(time.RFC3339Nano),
		CustomerID: c.id,
		Route:      route,
		Status:     status,
		IDs:        ids,
	})
}

func (ro *readOnlyServer) writeLine(entry any) {
	if ro.layer.Log == nil {
		return
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return
	}
	ro.logMu.Lock()
	defer ro.logMu.Unlock()
	_, _ = ro.layer.Log.Write(append(line, '\n'))
}

func isMissingObservation(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
