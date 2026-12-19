package layers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

func writeLayersFile(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte(body), 0o600); err != nil {
		t.Fatalf("write layers.json: %v", err)
	}
	return dir
}

func env(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := values[key]
		return v, ok
	}
}

func searchProblem(t *testing.T, v *Vendor) string {
	t.Helper()
	if v == nil {
		t.Fatal("expected a vendor layer, got nil")
	}
	_, err := v.Search(context.Background(), "anything", SearchOptions{})
	if err == nil {
		t.Fatal("expected the configuration problem as a search error")
	}
	return err.Error()
}

func TestLoadWithoutLayersFileDisablesTheVendorLayer(t *testing.T) {
	if v := LoadWithEnv(t.TempDir(), env(nil)); v != nil {
		t.Fatalf("expected nil vendor without layers.json, got %+v", v)
	}
}

func TestLoadWithoutVendorSectionDisablesTheVendorLayer(t *testing.T) {
	if v := LoadWithEnv(writeLayersFile(t, `{}`), env(nil)); v != nil {
		t.Fatalf("expected nil vendor without a vendor section, got %+v", v)
	}
}

func TestLoadDefaultsTimeoutTo3000ms(t *testing.T) {
	dir := writeLayersFile(t, `{"vendor": {"url": "https://memories.example.com", "token_env": "VENDOR_TOKEN"}}`)
	v := LoadWithEnv(dir, env(map[string]string{"VENDOR_TOKEN": "secret"}))
	if v == nil || v.problem != nil {
		t.Fatalf("expected a usable vendor, got %+v", v)
	}
	if v.Timeout() != 3000*time.Millisecond {
		t.Fatalf("timeout = %s, want 3s", v.Timeout())
	}
}

func TestLoadHonorsConfiguredTimeout(t *testing.T) {
	dir := writeLayersFile(t, `{"vendor": {"url": "https://memories.example.com", "token_env": "VENDOR_TOKEN", "timeout_ms": 250}}`)
	v := LoadWithEnv(dir, env(map[string]string{"VENDOR_TOKEN": "secret"}))
	if v.Timeout() != 250*time.Millisecond {
		t.Fatalf("timeout = %s, want 250ms", v.Timeout())
	}
}

func TestLoadProblemsBecomeSearchErrorsInsteadOfStartupFailures(t *testing.T) {
	cases := []struct {
		name string
		body string
		env  map[string]string
		want string
	}{
		{"malformed json", `{"vendor": `, nil, "invalid layers.json"},
		{"missing token variable", `{"vendor": {"url": "https://memories.example.com", "token_env": "VENDOR_TOKEN"}}`, nil, "VENDOR_TOKEN is not set"},
		{"empty token variable", `{"vendor": {"url": "https://memories.example.com", "token_env": "VENDOR_TOKEN"}}`, map[string]string{"VENDOR_TOKEN": "  "}, "VENDOR_TOKEN is not set"},
		{"missing token_env", `{"vendor": {"url": "https://memories.example.com"}}`, nil, "token_env is required"},
		{"bad url scheme", `{"vendor": {"url": "ftp://memories.example.com", "token_env": "VENDOR_TOKEN"}}`, map[string]string{"VENDOR_TOKEN": "secret"}, "invalid vendor url"},
		{"url without host", `{"vendor": {"url": "https://", "token_env": "VENDOR_TOKEN"}}`, map[string]string{"VENDOR_TOKEN": "secret"}, "invalid vendor url"},
		{"plain http to a remote host", `{"vendor": {"url": "http://memories.example.com", "token_env": "VENDOR_TOKEN"}}`, map[string]string{"VENDOR_TOKEN": "secret"}, "vendor url must use https"},
		{"plain http to a private address", `{"vendor": {"url": "http://10.0.0.7:7437", "token_env": "VENDOR_TOKEN"}}`, map[string]string{"VENDOR_TOKEN": "secret"}, "vendor url must use https"},
		{"plain http to a localhost lookalike", `{"vendor": {"url": "http://localhost.example.com", "token_env": "VENDOR_TOKEN"}}`, map[string]string{"VENDOR_TOKEN": "secret"}, "vendor url must use https"},
		{"negative timeout", `{"vendor": {"url": "https://memories.example.com", "token_env": "VENDOR_TOKEN", "timeout_ms": -1}}`, map[string]string{"VENDOR_TOKEN": "secret"}, "timeout_ms must be positive"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := searchProblem(t, LoadWithEnv(writeLayersFile(t, tc.body), env(tc.env)))
			if !strings.Contains(got, tc.want) {
				t.Fatalf("problem %q does not mention %q", got, tc.want)
			}
			if strings.Contains(got, "secret") {
				t.Fatalf("problem leaks the token: %q", got)
			}
		})
	}
}

func TestFuseInterleavesByReciprocalRankWithTiesToLocal(t *testing.T) {
	got := Fuse([]string{"a", "b", "c"}, []string{"x", "y"}, 0)
	want := []string{"a", "x", "b", "y", "c"}
	if !slices.Equal(got, want) {
		t.Fatalf("Fuse = %v, want %v", got, want)
	}
}

func TestFuseSumsTheScoresOfAKeyInBothLists(t *testing.T) {
	got := Fuse([]string{"a", "b"}, []string{"x", "b"}, 0)
	want := []string{"b", "a", "x"}
	if !slices.Equal(got, want) {
		t.Fatalf("Fuse = %v, want %v", got, want)
	}
}

func TestFuseAppliesLimitAfterTheMerge(t *testing.T) {
	got := Fuse([]string{"a", "b", "c"}, []string{"x", "y", "z"}, 3)
	want := []string{"a", "x", "b"}
	if !slices.Equal(got, want) {
		t.Fatalf("Fuse = %v, want %v", got, want)
	}
}

func TestFuseKeepsTheFirstRankOfARepeatedKey(t *testing.T) {
	got := Fuse(nil, []string{"x", "y", "x"}, 0)
	want := []string{"x", "y"}
	if !slices.Equal(got, want) {
		t.Fatalf("Fuse = %v, want %v", got, want)
	}
}

func ptr(s string) *string { return &s }

func vendorResult(id int64, topicKey, updatedAt string) SearchEntry {
	r := SearchEntry{ID: id, Type: "decision", Title: "vendor", UpdatedAt: updatedAt}
	if topicKey != "" {
		r.TopicKey = ptr(topicKey)
	}
	return r
}

func localObservation(id int64, typ, topicKey, updatedAt string) store.Observation {
	return store.Observation{ID: id, Type: typ, TopicKey: ptr(topicKey), UpdatedAt: updatedAt}
}

func TestResolveShadowsAVendorMemoryWithTheLocalOneOfTheSameTopicKey(t *testing.T) {
	overlay := NewOverlay([]store.Observation{localObservation(7, "decision", "arch/auth", "2026-12-10 10:00:00")})
	got := overlay.Resolve([]SearchEntry{vendorResult(1234, "arch/auth", "2026-12-01 10:00:00")})
	if len(got) != 1 || got[0].Override == nil || got[0].Override.ID != 7 {
		t.Fatalf("expected vendor:1234 shadowed by #7, got %+v", got)
	}
	if got[0].Stale {
		t.Fatal("a vendor memory older than its override is not stale")
	}
}

func TestResolveNeverShadowsAVendorMemoryWithoutTopicKey(t *testing.T) {
	overlay := NewOverlay([]store.Observation{localObservation(7, "decision", "", "2026-12-10 10:00:00")})
	got := overlay.Resolve([]SearchEntry{vendorResult(1234, "", "2026-12-01 10:00:00")})
	if len(got) != 1 || got[0].Override != nil {
		t.Fatalf("expected vendor:1234 unshadowed, got %+v", got)
	}
}

func TestResolveFlagsStaleWhenTheVendorChangedAfterTheOverride(t *testing.T) {
	overlay := NewOverlay([]store.Observation{localObservation(7, "decision", "arch/auth", "2026-12-01 10:00:00")})
	got := overlay.Resolve([]SearchEntry{vendorResult(1234, "arch/auth", "2026-12-10T10:00:00Z")})
	if len(got) != 1 || !got[0].Stale {
		t.Fatalf("expected a stale override, got %+v", got)
	}
}

func TestResolveDropsSuppressedVendorMemories(t *testing.T) {
	overlay := NewOverlay([]store.Observation{
		localObservation(7, SuppressionType, "arch/auth", "2026-12-10 10:00:00"),
		localObservation(8, "decision", "arch/auth", "2026-12-11 10:00:00"),
	})
	got := overlay.Resolve([]SearchEntry{
		vendorResult(1, "arch/auth", "2026-12-01 10:00:00"),
		vendorResult(2, "arch/other", "2026-12-01 10:00:00"),
	})
	if len(got) != 1 || got[0].Vendor.ID != 2 {
		t.Fatalf("expected only vendor:2 to survive suppression, got %+v", got)
	}
}

func TestResolveUsesTheMostRecentlyUpdatedOverride(t *testing.T) {
	overlay := NewOverlay([]store.Observation{
		localObservation(7, "decision", "arch/auth", "2026-12-01 10:00:00"),
		localObservation(9, "decision", "arch/auth", "2026-12-05 10:00:00"),
		localObservation(8, "decision", "arch/auth", "2026-12-03 10:00:00"),
	})
	got := overlay.Resolve([]SearchEntry{vendorResult(1, "arch/auth", "2026-11-01 10:00:00")})
	if len(got) != 1 || got[0].Override == nil || got[0].Override.ID != 9 {
		t.Fatalf("expected #9 as the override, got %+v", got)
	}
}

func TestIsStaleComparesInstantsAcrossTimestampLayouts(t *testing.T) {
	cases := []struct {
		vendor, local string
		want          bool
	}{
		{"2026-12-10 10:00:01", "2026-12-10 10:00:00", true},
		{"2026-12-10 10:00:00", "2026-12-10 10:00:00", false},
		{"2026-12-10T09:00:00Z", "2026-12-10 10:00:00", false},
		{"2026-12-10T11:00:00+00:00", "2026-12-10 10:00:00", true},
		{"not a time", "2026-12-10 10:00:00", false},
	}
	for _, tc := range cases {
		if got := IsStale(tc.vendor, tc.local); got != tc.want {
			t.Errorf("IsStale(%q, %q) = %v, want %v", tc.vendor, tc.local, got, tc.want)
		}
	}
}

func TestLoadAllowsPlainHTTPOnlyToLoopbackHosts(t *testing.T) {
	for _, url := range []string{"http://localhost:7437", "http://LOCALHOST", "http://127.0.0.1:7437", "http://127.8.9.10", "http://[::1]:7437", "https://memories.example.com"} {
		t.Run(url, func(t *testing.T) {
			body := `{"vendor": {"url": "` + url + `", "token_env": "VENDOR_TOKEN"}}`
			v := LoadWithEnv(writeLayersFile(t, body), env(map[string]string{"VENDOR_TOKEN": "secret"}))
			if v == nil || v.problem != nil {
				t.Fatalf("expected %s to be accepted, got %+v", url, v)
			}
		})
	}
}

func TestVendorNeverFollowsRedirects(t *testing.T) {
	var followed int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		followed++
		w.Header().Set(RevisionHeader, "elsewhere")
		_, _ = w.Write([]byte(`{"results": [{"id": 1, "title": "redirected"}]}`))
	}))
	t.Cleanup(target.Close)
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(vendor.Close)
	body := `{"vendor": {"url": "` + vendor.URL + `", "token_env": "VENDOR_TOKEN"}}`
	v := LoadWithEnv(writeLayersFile(t, body), env(map[string]string{"VENDOR_TOKEN": "secret"}))

	page, err := v.Search(context.Background(), "anything", SearchOptions{})
	if err == nil || err.Error() != "vendor server answered HTTP 302" {
		t.Fatalf("search = %+v, %v; want the 302 as an error", page, err)
	}
	if _, _, err := v.Observation(context.Background(), 1); err == nil || err.Error() != "vendor server answered HTTP 302" {
		t.Fatalf("observation err = %v; want the 302 as an error", err)
	}
	if followed != 0 {
		t.Fatalf("the client followed %d redirects", followed)
	}
}
