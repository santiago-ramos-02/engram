package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Gentleman-Programming/engram/v3/internal/server"
	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// serveFlagValue reads `--flag value` or `--flag=value` at args[i] and returns
// the value with the index of the last consumed argument.
func serveFlagValue(args []string, i int, flag, kind string) (string, int, error) {
	if value, ok := strings.CutPrefix(args[i], flag+"="); ok {
		if value = strings.TrimSpace(value); value == "" {
			return "", i, fmt.Errorf("%s requires %s", flag, kind)
		}
		return value, i, nil
	}
	if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
		return "", i, fmt.Errorf("%s requires %s", flag, kind)
	}
	return strings.TrimSpace(args[i+1]), i + 1, nil
}

// validateReadOnlyServe keeps the vendor-only flags tied to --read-only. A
// vendor server without tokens would be open to everyone, one without a
// revision could not tell clients which release they read, and one without a
// usage file could not enforce the monthly cap across restarts.
func validateReadOnlyServe(options *serveOptions, coverageAlert, maxFetches string) error {
	if !options.readOnly {
		for _, flag := range []struct{ name, value string }{
			{"--tokens", options.tokensFile},
			{"--revision", options.revision},
			{"--usage", options.usageFile},
			{"--coverage-alert", coverageAlert},
			{"--max-fetches", maxFetches},
		} {
			if flag.value != "" {
				return fmt.Errorf("%s requires --read-only", flag.name)
			}
		}
		return nil
	}
	switch {
	case options.tokensFile == "":
		return fmt.Errorf("--read-only requires --tokens <file>")
	case options.revision == "":
		return fmt.Errorf("--read-only requires --revision <revision>")
	case options.usageFile == "":
		return fmt.Errorf("--read-only requires --usage <file>")
	}
	if coverageAlert != "" {
		n, err := strconv.Atoi(coverageAlert)
		if err != nil || n < 1 || n > 100 {
			return fmt.Errorf("--coverage-alert must be a whole percentage from 1 to 100")
		}
		options.coverageAlert = n
	}
	if maxFetches != "" {
		n, err := strconv.Atoi(maxFetches)
		if err != nil || n < 1 {
			return fmt.Errorf("--max-fetches must be a positive integer")
		}
		options.maxFetches = n
	}
	return nil
}

// readOnlyServeLayer fails at startup on an unreadable tokens file, so a
// misconfigured vendor server never comes up answering only 503s. The usage
// file stays outside the data directory so the store format never changes.
func readOnlyServeLayer(cfg store.Config, options serveOptions) (server.ReadOnlyLayer, error) {
	if _, err := os.ReadFile(options.tokensFile); err != nil {
		return server.ReadOnlyLayer{}, fmt.Errorf("read-only serve cannot read tokens file: %w", err)
	}
	inside, err := pathWithin(cfg.DataDir, options.usageFile)
	if err != nil {
		return server.ReadOnlyLayer{}, err
	}
	if inside {
		return server.ReadOnlyLayer{}, fmt.Errorf("--usage must be outside the data directory %s", cfg.DataDir)
	}
	return server.ReadOnlyLayer{
		TokensFile:           options.tokensFile,
		Revision:             options.revision,
		UsageFile:            options.usageFile,
		MaxFetches:           options.maxFetches,
		CoverageAlertPercent: options.coverageAlert,
		Log:                  os.Stderr,
	}, nil
}

func pathWithin(dir, path string) (bool, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false, err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false, err
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		// Different volumes on Windows: the path cannot be inside dir.
		return false, nil
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))), nil
}
