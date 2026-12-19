package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
)

func readOnlyArgs(extra ...string) []string {
	return append([]string{"--read-only", "--tokens", "tokens.txt", "--revision", "r1", "--usage", "usage.json"}, extra...)
}

func TestResolveServeOptionsValidatesReadOnlyFlags(t *testing.T) {
	for _, tt := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "read-only needs tokens", args: []string{"--read-only", "--revision", "r1", "--usage", "u"}, wantErr: "--read-only requires --tokens <file>"},
		{name: "read-only needs revision", args: []string{"--read-only", "--tokens", "tokens.txt", "--usage", "u"}, wantErr: "--read-only requires --revision <revision>"},
		{name: "read-only needs usage", args: []string{"--read-only", "--tokens", "tokens.txt", "--revision", "r1"}, wantErr: "--read-only requires --usage <file>"},
		{name: "tokens without read-only", args: []string{"--tokens", "tokens.txt"}, wantErr: "--tokens requires --read-only"},
		{name: "revision without read-only", args: []string{"--revision=r1"}, wantErr: "--revision requires --read-only"},
		{name: "usage without read-only", args: []string{"--usage", "usage.json"}, wantErr: "--usage requires --read-only"},
		{name: "coverage alert without read-only", args: []string{"--coverage-alert", "30"}, wantErr: "--coverage-alert requires --read-only"},
		{name: "max fetches without read-only", args: []string{"--max-fetches=50"}, wantErr: "--max-fetches requires --read-only"},
		{name: "tokens needs a path", args: []string{"--read-only", "--revision", "r1", "--tokens"}, wantErr: "--tokens requires a path"},
		{name: "tokens equals needs a path", args: []string{"--read-only", "--revision", "r1", "--tokens="}, wantErr: "--tokens requires a path"},
		{name: "revision needs a value", args: []string{"--read-only", "--tokens", "tokens.txt", "--revision"}, wantErr: "--revision requires a value"},
		{name: "usage needs a path", args: readOnlyArgs("--usage="), wantErr: "--usage requires a path"},
		{name: "coverage alert needs a value", args: readOnlyArgs("--coverage-alert"), wantErr: "--coverage-alert requires a value"},
		{name: "coverage alert above 100", args: readOnlyArgs("--coverage-alert", "101"), wantErr: "--coverage-alert must be a whole percentage from 1 to 100"},
		{name: "coverage alert zero", args: readOnlyArgs("--coverage-alert=0"), wantErr: "--coverage-alert must be a whole percentage from 1 to 100"},
		{name: "coverage alert not a number", args: readOnlyArgs("--coverage-alert", "half"), wantErr: "--coverage-alert must be a whole percentage from 1 to 100"},
		{name: "max fetches zero", args: readOnlyArgs("--max-fetches", "0"), wantErr: "--max-fetches must be a positive integer"},
		{name: "max fetches not a number", args: readOnlyArgs("--max-fetches=many"), wantErr: "--max-fetches must be a positive integer"},
		{name: "read-only with session-owned", args: readOnlyArgs("--session-owned"), wantErr: "--read-only cannot be combined with --session-owned"},
		{name: "session-owned first with read-only", args: []string{"--session-owned", "--read-only"}, wantErr: "--read-only cannot be combined with --session-owned"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("ENGRAM_PORT", "")
			t.Setenv("ENGRAM_SOCKET", "")
			_, err := resolveServeOptions(tt.args)
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestResolveServeOptionsAcceptsReadOnlyMode(t *testing.T) {
	t.Setenv("ENGRAM_PORT", "")
	t.Setenv("ENGRAM_SOCKET", "")
	options, err := resolveServeOptions([]string{"8090", "--read-only", "--tokens=/srv/tokens", "--revision", "2026.12.3", "--usage", "/srv/usage.json", "--coverage-alert", "25", "--max-fetches=80"})
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := serveOptions{port: 8090, readOnly: true, tokensFile: "/srv/tokens", revision: "2026.12.3", usageFile: "/srv/usage.json", coverageAlert: 25, maxFetches: 80}
	if options != want {
		t.Fatalf("options = %+v, want %+v", options, want)
	}
	defaults, err := resolveServeOptions(readOnlyArgs())
	if err != nil || defaults.coverageAlert != 0 || defaults.maxFetches != 0 {
		t.Fatalf("defaults = %+v (err %v); want zero so the server applies its defaults", defaults, err)
	}
	plain, err := resolveServeOptions(nil)
	if err != nil || plain != (serveOptions{port: 7437}) {
		t.Fatalf("plain serve options = %+v, err %v; want no read-only layer", plain, err)
	}
}

func TestUsageDocumentsReadOnlyServeFlags(t *testing.T) {
	stdout, _ := captureOutput(t, func() { printUsage() })
	for _, want := range []string{
		"serve [port] --read-only --tokens FILE --revision REV --usage FILE",
		"[--coverage-alert PERCENT] [--max-fetches N]",
		"[max_fetches=N]",
		"this % of",
		"(default 30)",
		"(default 50)",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("usage missing %q", want)
		}
	}
}

func writeVendorTokens(t *testing.T, token string) string {
	t.Helper()
	digest := sha256.Sum256([]byte(token))
	tokens := filepath.Join(t.TempDir(), "tokens")
	if err := os.WriteFile(tokens, []byte(hex.EncodeToString(digest[:])+" acme\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return tokens
}

func TestServeWithReadOnlyServesOnlyTheVendorLayer(t *testing.T) {
	stubRuntimeHooks(t)
	cfg := testConfig(t)
	t.Setenv("ENGRAM_RUN_READY_FILE", "")
	t.Setenv("ENGRAM_RUN_READY_TOKEN", "")
	t.Setenv("ENGRAM_CLOUD_AUTOSYNC", "0")
	tokens := writeVendorTokens(t, "vendor-token")
	usage := filepath.Join(t.TempDir(), "usage.json")
	// Early bind would answer "starting" without the revision header.
	listenLocalStartup = func(int) (*server.LocalStartup, error) {
		t.Error("read-only serve must not early-bind")
		return nil, nil
	}
	responses := map[string]*httptest.ResponseRecorder{}
	startHTTP = func(srv *server.Server) error {
		for _, tc := range []struct{ method, path string }{
			{http.MethodGet, "/layer/info"},
			{http.MethodGet, "/export"},
			{http.MethodPost, "/observations"},
		} {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
			req.Header.Set("Authorization", "Bearer vendor-token")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			responses[tc.method+" "+tc.path] = rec
		}
		return nil
	}
	if err := serveWith(cfg, serveOptions{port: 7437, readOnly: true, tokensFile: tokens, revision: "2026.12.3", usageFile: usage}); err != nil {
		t.Fatalf("serveWith: %v", err)
	}
	info := responses["GET /layer/info"]
	if info.Code != http.StatusOK || !strings.Contains(info.Body.String(), `"revision":"2026.12.3"`) || info.Header().Get(server.LayerRevisionHeader) != "2026.12.3" {
		t.Fatalf("layer info = %d %s", info.Code, info.Body.String())
	}
	if code := responses["GET /export"].Code; code != http.StatusNotFound {
		t.Fatalf("export = %d, want 404", code)
	}
	if code := responses["POST /observations"].Code; code != http.StatusForbidden {
		t.Fatalf("save = %d, want 403", code)
	}
}

func TestServeWithReadOnlyRefusesToStartMisconfigured(t *testing.T) {
	stubRuntimeHooks(t)
	cfg := testConfig(t)
	tokens := writeVendorTokens(t, "vendor-token")
	corruptUsage := filepath.Join(t.TempDir(), "usage.json")
	if err := os.WriteFile(corruptUsage, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	startHTTP = func(*server.Server) error {
		t.Error("misconfigured read-only server started")
		return nil
	}
	for _, tc := range []struct {
		name       string
		options    serveOptions
		wantPrefix string
	}{
		{"unreadable tokens file", serveOptions{tokensFile: filepath.Join(t.TempDir(), "missing"), usageFile: filepath.Join(t.TempDir(), "u.json")}, "read-only serve cannot read tokens file: "},
		{"usage file inside the data directory", serveOptions{tokensFile: tokens, usageFile: filepath.Join(cfg.DataDir, "usage.json")}, "--usage must be outside the data directory"},
		{"corrupt usage file", serveOptions{tokensFile: tokens, usageFile: corruptUsage}, "read usage file "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := tc.options
			options.port, options.readOnly, options.revision = 7437, true, "r1"
			err := serveWith(cfg, options)
			if err == nil || !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Fatalf("err = %v, want prefix %q", err, tc.wantPrefix)
			}
		})
	}
}
