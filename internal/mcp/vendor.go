package mcp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Gentleman-Programming/engram/v3/internal/layers"
	projectpkg "github.com/Gentleman-Programming/engram/v3/internal/project"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
	"github.com/Gentleman-Programming/engram/v3/internal/timeutil"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	vendorRefPrefix       = "vendor:"
	vendorReadOnlyMessage = "vendor memories are read-only; save a local memory with the same topic_key instead"
	vendorUnavailable     = "vendor unavailable: "

	// searchPreviewRunes matches the store's preview: substr(content, 1, 300).
	searchPreviewRunes = 300
	// overrideLookupLimit is the store's maximum search page; more local
	// memories than this sharing one topic_key in a project is not a real case.
	overrideLookupLimit = 20
)

// Tool description suffixes, added only when a vendor layer is configured so
// that tools without layers.json stay byte-identical.
const (
	vendorSearchDescription         = " With a vendor layer configured, results also include read-only vendor memories labeled [vendor <revision>] with IDs like vendor:1234. A local memory with the same topic_key replaces a vendor memory and lists it as shadowed; a local observation of type vendor-suppression with its topic_key hides it. When the vendor server fails, local results come with a \"vendor unavailable: <reason>\" notice."
	vendorGetObservationDescription = " Fetch a vendor memory from mem_search with id: \"vendor:1234\", or id: 1234 with layer: \"vendor\"."
	vendorWriteDescription          = " Vendor memories (vendor:<id>) are read-only; save a local memory with the same topic_key instead."
)

func describeWithVendor(cfg MCPConfig, description, vendorSuffix string) string {
	if cfg.Vendor == nil {
		return description
	}
	return description + vendorSuffix
}

func parseVendorRef(raw string) (int64, bool) {
	digits, ok := strings.CutPrefix(strings.TrimSpace(raw), vendorRefPrefix)
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(digits, 10, 64)
	return id, err == nil && id > 0
}

// rejectVendorWrites refuses any write whose ID arguments name a vendor memory,
// before the write is queued or any request is sent. Without a vendor layer it
// returns the handler unchanged.
func rejectVendorWrites(cfg MCPConfig, handler server.ToolHandlerFunc, idKeys ...string) server.ToolHandlerFunc {
	if cfg.Vendor == nil {
		return handler
	}
	return func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		for _, key := range idKeys {
			if ref, ok := req.GetArguments()[key].(string); ok && strings.HasPrefix(strings.TrimSpace(ref), vendorRefPrefix) {
				return mcp.NewToolResultError(vendorReadOnlyMessage), nil
			}
		}
		return handler(ctx, req)
	}
}

func vendorLabel(revision string) string {
	revision = oneLine(revision)
	if revision == "" {
		return "[vendor]"
	}
	return "[vendor " + revision + "]"
}

func vendorShadowRef(id int64, revision string) string {
	revision = oneLine(revision)
	if revision == "" {
		return fmt.Sprintf("vendor:%d", id)
	}
	return fmt.Sprintf("vendor:%d @ %s", id, revision)
}

// oneLine keeps vendor text on its own line so it cannot start a block of
// its own. strings.Fields also splits on Unicode line separators.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// vendorTime renders a vendor timestamp on one line: FormatLocal returns a
// timestamp it cannot parse unchanged, line breaks included.
func vendorTime(s string) string {
	return oneLine(timeutil.FormatLocal(s))
}

// indentVendorContent indents every continuation line of vendor content, so
// vendor text never starts at column 0 where result headers live and cannot
// pass itself off as another (local) result.
func indentVendorContent(s string) string {
	s = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(s)
	return strings.ReplaceAll(s, "\n", "\n    ")
}

func runePreview(content string) (string, bool) {
	if utf8.RuneCountInString(content) <= searchPreviewRunes {
		return content, false
	}
	return string([]rune(content)[:searchPreviewRunes]), true
}

func previewOf(obs store.Observation) store.SearchPreviewResult {
	preview, truncated := runePreview(obs.Content)
	return store.SearchPreviewResult{
		ID: obs.ID, SyncID: obs.SyncID, Type: obs.Type, Title: obs.Title,
		Preview: preview, Truncated: truncated,
		Project: obs.Project, TopicKey: obs.TopicKey, Scope: obs.Scope, Org: obs.Org,
		ReviewAfter: obs.ReviewAfter, Pinned: obs.Pinned, CreatedAt: obs.CreatedAt,
	}
}

// ─── mem_search ─────────────────────────────────────────────────────────────

type vendorSearchOutcome struct {
	page layers.Page
	err  error
}

func startVendorSearch(ctx context.Context, vendor *layers.Vendor, query string, opts layers.SearchOptions) <-chan vendorSearchOutcome {
	out := make(chan vendorSearchOutcome, 1)
	go func() {
		page, err := vendor.Search(ctx, query, opts)
		out <- vendorSearchOutcome{page: page, err: err}
	}()
	return out
}

// loadVendorOverlay finds the local memories that share a topic_key with the
// vendor results, in the project the search resolved to ("" for all projects).
func loadVendorOverlay(ctx context.Context, s *store.Store, project string, vendor []layers.SearchEntry) (layers.Overlay, error) {
	seen := map[string]bool{}
	var local []store.Observation
	for _, r := range vendor {
		if r.TopicKey == nil || *r.TopicKey == "" || seen[*r.TopicKey] {
			continue
		}
		key := *r.TopicKey
		seen[key] = true
		// A query naming a topic_key ("family/slug") makes the store look it up
		// exactly before full-text matching; only exact matches are kept.
		hits, err := s.SearchContext(ctx, key, store.SearchOptions{Project: project, Limit: overrideLookupLimit})
		if err != nil {
			return layers.Overlay{}, err
		}
		for _, hit := range hits {
			if hit.TopicKey != nil && *hit.TopicKey == key {
				local = append(local, hit.Observation)
			}
		}
	}
	return layers.NewOverlay(local), nil
}

type vendorShadow struct {
	id             int64
	stale          bool
	localUpdatedAt string
}

// federatedItem is one merged result: a local memory (possibly overriding
// vendor memories) or a vendor memory shown as is.
type federatedItem struct {
	local   *store.SearchPreviewResult
	vendor  *layers.SearchEntry
	shadows []vendorShadow
}

type federatedSearch struct {
	store     *store.Store
	detRes    projectpkg.DetectionResult
	project   string
	query     string
	limit     int
	compact   bool
	local     []store.SearchPreviewResult
	relations map[string]store.ObservationRelations
	vendor    vendorSearchOutcome
	activity  *SessionActivity
	sessionID string
}

func (f federatedSearch) result(ctx context.Context) (*mcp.CallToolResult, error) {
	items := map[string]*federatedItem{}
	localKeys := make([]string, 0, len(f.local))
	for i := range f.local {
		key := fmt.Sprintf("#%d", f.local[i].ID)
		items[key] = &federatedItem{local: &f.local[i]}
		localKeys = append(localKeys, key)
	}

	notice := ""
	revision := f.vendor.page.Revision
	var vendorKeys []string
	var injected []store.SearchPreviewResult
	if f.vendor.err != nil {
		notice = f.vendor.err.Error()
	} else if overlay, err := loadVendorOverlay(ctx, f.store, f.project, f.vendor.page.Results); err != nil {
		notice = "local override lookup failed: " + err.Error()
	} else {
		for _, r := range overlay.Resolve(f.vendor.page.Results) {
			if r.Override == nil {
				key := vendorRefPrefix + strconv.FormatInt(r.Vendor.ID, 10)
				if _, ok := items[key]; !ok {
					items[key] = &federatedItem{vendor: &r.Vendor}
				}
				vendorKeys = append(vendorKeys, key)
				continue
			}
			key := fmt.Sprintf("#%d", r.Override.ID)
			item, ok := items[key]
			if !ok {
				preview := previewOf(*r.Override)
				item = &federatedItem{local: &preview}
				items[key] = item
				injected = append(injected, preview)
			}
			item.shadows = append(item.shadows, vendorShadow{id: r.Vendor.ID, stale: r.Stale, localUpdatedAt: r.Override.UpdatedAt})
			vendorKeys = append(vendorKeys, key)
		}
	}

	relations := f.relations
	if len(injected) > 0 {
		extra, err := f.store.SearchPreviewRelationsContext(ctx, injected)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Search error: %s. Try simpler keywords.", err)), nil
		}
		relations = make(map[string]store.ObservationRelations, len(f.relations)+len(extra))
		for k, v := range f.relations {
			relations[k] = v
		}
		for k, v := range extra {
			relations[k] = v
		}
	}

	order := layers.Fuse(localKeys, vendorKeys, f.limit)
	noticeLine := ""
	extra := map[string]any{}
	if notice != "" {
		noticeLine = vendorUnavailable + notice
		extra["vendor_unavailable"] = notice
	}

	if len(order) == 0 {
		text := fmt.Sprintf("No memories found for: %q", f.query)
		if noticeLine != "" {
			text += "\n" + noticeLine
		}
		if len(extra) == 0 {
			extra = nil
		}
		return respondWithProject(f.detRes, text, extra), nil
	}

	entries := make([]map[string]any, 0, len(order))
	var b strings.Builder
	if f.compact {
		fmt.Fprintf(&b, "Found %d memories.", len(order))
		if noticeLine != "" {
			b.WriteString("\n" + noticeLine)
		}
	} else {
		fmt.Fprintf(&b, "Found %d memories:\n\n", len(order))
	}
	anyTruncated := false
	for i, key := range order {
		item := items[key]
		var entry map[string]any
		switch {
		case item.local != nil && f.compact:
			entry = store.CompactSearchProjection([]store.SearchPreviewResult{*item.local}, relations)[0]
		case item.local != nil:
			if writeLocalSearchBlock(&b, i+1, *item.local, relations) {
				anyTruncated = true
			}
			for _, shadow := range item.shadows {
				fmt.Fprintf(&b, "    shadows: %s\n", vendorShadowRef(shadow.id, revision))
				if shadow.stale {
					fmt.Fprintf(&b, "    stale override: vendor changed since %s\n", timeutil.FormatLocal(shadow.localUpdatedAt))
				}
			}
			entry = localSearchEntry(*item.local)
		default:
			if !f.compact && writeVendorSearchBlock(&b, i+1, *item.vendor, revision) {
				anyTruncated = true
			}
			entry = vendorSearchEntry(*item.vendor, revision, f.compact)
		}
		if len(item.shadows) > 0 {
			shadows := make([]map[string]any, 0, len(item.shadows))
			for _, shadow := range item.shadows {
				shadows = append(shadows, map[string]any{"id": vendorRefPrefix + strconv.FormatInt(shadow.id, 10), "revision": revision, "stale": shadow.stale})
			}
			entry["shadows"] = shadows
		}
		entries = append(entries, entry)
		if !f.compact {
			b.WriteString("\n")
		}
	}
	if !f.compact {
		if anyTruncated {
			b.WriteString(searchPreviewFooter)
		}
		if noticeLine != "" {
			b.WriteString(noticeLine + "\n")
		}
	}

	resultText := b.String()
	if nudge := f.activity.NudgeIfNeededForProject(f.sessionID, f.project); nudge != "" {
		resultText += nudge
	}
	extra["results"] = entries
	return respondWithProject(f.detRes, resultText, extra), nil
}

// writeVendorSearchBlock renders one vendor result from its compact preview.
// Its header carries the vendor label and the vendor: ID, and its preview
// stays indented, so vendor text always reads as labeled data.
func writeVendorSearchBlock(b *strings.Builder, n int, r layers.SearchEntry, revision string) bool {
	preview := r.Preview
	if r.Truncated {
		preview += " [preview]"
	}
	projectDisplay := ""
	if r.Project != nil {
		projectDisplay = " | project: " + oneLine(*r.Project)
	}
	fmt.Fprintf(b, "[%d] %s%d %s (%s) — %s\n    %s\n    %s%s | scope: %s\n",
		n, vendorRefPrefix, r.ID, vendorLabel(revision), oneLine(r.Type), oneLine(r.Title),
		indentVendorContent(preview),
		vendorTime(r.CreatedAt), projectDisplay, oneLine(r.Scope))
	return r.Truncated
}

func vendorSearchEntry(r layers.SearchEntry, revision string, compact bool) map[string]any {
	entry := map[string]any{
		"id":       r.ID,
		"layer":    "vendor",
		"revision": revision,
		"sync_id":  r.SyncID,
		"title":    r.Title,
		"type":     r.Type,
		"state":    r.State,
		"scope":    r.Scope,
	}
	if r.Project != nil {
		entry["project"] = *r.Project
	}
	if r.TopicKey != nil && *r.TopicKey != "" {
		entry["topic_key"] = *r.TopicKey
	}
	if r.Org != nil {
		entry["org"] = *r.Org
	}
	if r.ReviewAfter != nil {
		entry["review_after"] = *r.ReviewAfter
	}
	if compact {
		entry["preview"] = r.Preview
		entry["truncated"] = r.Truncated
	}
	return entry
}

// ─── mem_get_observation ────────────────────────────────────────────────────

// vendorObservationID reports whether a mem_get_observation call names a
// vendor memory: id "vendor:1234", or a numeric id with layer "vendor".
func vendorObservationID(req mcp.CallToolRequest) (int64, bool, *mcp.CallToolResult) {
	args := req.GetArguments()
	layer := ""
	if raw, ok := args["layer"]; ok && raw != nil {
		value, isString := raw.(string)
		if !isString || (value != "" && value != "vendor") {
			return 0, false, mcp.NewToolResultError(fmt.Sprintf("invalid layer %q: must be \"vendor\"", fmt.Sprint(raw)))
		}
		layer = value
	}
	if ref, ok := args["id"].(string); ok {
		id, isVendor := parseVendorRef(ref)
		return id, isVendor, nil
	}
	if layer != "vendor" {
		return 0, false, nil
	}
	id, err := int64Arg(req, "id", 0)
	if err != nil {
		return 0, false, mcp.NewToolResultError(err.Error())
	}
	if id <= 0 {
		return 0, false, mcp.NewToolResultError("id is required")
	}
	return id, true, nil
}

func handleGetVendorObservation(ctx context.Context, s *store.Store, cfg MCPConfig, activity *SessionActivity, req mcp.CallToolRequest, id int64) (*mcp.CallToolResult, error) {
	if boolArg(req, "include_history", false) {
		return mcp.NewToolResultError("include_history is not available for vendor memories"), nil
	}
	obs, revision, err := cfg.Vendor.Observation(ctx, id)
	if errors.Is(err, layers.ErrNotFound) {
		return mcp.NewToolResultError(fmt.Sprintf("Observation %s%d not found", vendorRefPrefix, id)), nil
	}
	if err != nil {
		return mcp.NewToolResultError(vendorUnavailable + err.Error()), nil
	}

	projectOverride, _ := req.GetArguments()["project"].(string)
	detRes, detErr := resolveReadProjectWithProcessOverride(s, projectOverride, cfg.DefaultProject)
	if detErr != nil {
		return readProjectErrorResult(activity, detRes, detErr), nil
	}

	// Every metadata line comes before the content and every content line is
	// indented, so vendor content cannot forge metadata or another result.
	var b strings.Builder
	fmt.Fprintf(&b, "%s%d %s [%s] %s", vendorRefPrefix, id, vendorLabel(revision), oneLine(obs.Type), oneLine(obs.Title))
	if obs.Project != nil {
		b.WriteString("\nProject: " + oneLine(*obs.Project))
	}
	b.WriteString("\nScope: " + oneLine(obs.Scope))
	if obs.TopicKey != nil {
		b.WriteString("\nTopic: " + oneLine(*obs.TopicKey))
	}
	b.WriteString("\nCreated: " + vendorTime(obs.CreatedAt))
	b.WriteString("\n    " + indentVendorContent(obs.Content))
	text := b.String()
	return respondWithProject(detRes, text, map[string]any{"layer": "vendor", "revision": revision}), nil
}
