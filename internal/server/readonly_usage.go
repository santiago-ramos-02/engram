package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// usageLedger is the read-only server's per-customer record: the IDs search
// returned (fetch is allowed only for those) and the distinct memories
// fetched per UTC month (the cap and the coverage alert). It never holds
// query text. One mutex serializes decisions with their file writes so
// concurrent fetches cannot exceed a cap.
type usageLedger struct {
	mu        sync.Mutex
	path      string
	customers map[string]*customerUsage
}

type customerUsage struct {
	searched map[int64]bool
	months   map[string]*monthUsage
}

type monthUsage struct {
	fetched map[int64]bool
	alerted bool
}

type usageFileData struct {
	Customers map[string]customerUsageData `json:"customers"`
}

type customerUsageData struct {
	Searched []int64                   `json:"searched"`
	Months   map[string]monthUsageData `json:"months"`
}

type monthUsageData struct {
	Fetched         []int64 `json:"fetched"`
	CoverageAlerted bool    `json:"coverage_alerted,omitempty"`
}

func loadUsageLedger(path string) (*usageLedger, error) {
	if path == "" {
		return nil, errors.New("read-only layer requires a usage file")
	}
	ledger := &usageLedger{path: path, customers: map[string]*customerUsage{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ledger, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read usage file: %w", err)
	}
	var data usageFileData
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("read usage file %s: %w", path, err)
	}
	for id, c := range data.Customers {
		usage := ledger.customer(id)
		for _, searched := range c.Searched {
			usage.searched[searched] = true
		}
		for month, m := range c.Months {
			mu := usage.month(month)
			mu.alerted = m.CoverageAlerted
			for _, fetched := range m.Fetched {
				mu.fetched[fetched] = true
			}
		}
	}
	return ledger, nil
}

func (l *usageLedger) customer(id string) *customerUsage {
	c, ok := l.customers[id]
	if !ok {
		c = &customerUsage{searched: map[int64]bool{}, months: map[string]*monthUsage{}}
		l.customers[id] = c
	}
	return c
}

func (c *customerUsage) month(month string) *monthUsage {
	m, ok := c.months[month]
	if !ok {
		m = &monthUsage{fetched: map[int64]bool{}}
		c.months[month] = m
	}
	return m
}

func (l *usageLedger) recordSearched(customerID string, ids []int64) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	usage := l.customer(customerID)
	var added []int64
	for _, id := range ids {
		if !usage.searched[id] {
			usage.searched[id] = true
			added = append(added, id)
		}
	}
	if len(added) == 0 {
		return nil
	}
	if err := l.save(); err != nil {
		for _, id := range added {
			delete(usage.searched, id)
		}
		return err
	}
	return nil
}

type coverageAlert struct {
	Event    string `json:"event"`
	Customer string `json:"customer"`
	Fetched  int    `json:"fetched"`
	Total    int    `json:"total"`
	Month    string `json:"month"`
}

type fetchOutcome struct {
	status      int
	observation *store.Observation
	alert       *coverageAlert
	err         error
}

// fetch decides one GET /observations/{id}: unsearched and missing IDs are
// indistinguishable, re-reads within the month are free, and a new memory
// past the customer's cap is refused before the store is read.
func (l *usageLedger) fetch(c customer, id int64, now time.Time, read func() (*store.Observation, error), total func() (int, error), alertPercent int) fetchOutcome {
	l.mu.Lock()
	defer l.mu.Unlock()
	usage := l.customer(c.id)
	if !usage.searched[id] {
		return fetchOutcome{status: http.StatusNotFound}
	}
	monthKey := now.Format("2006-01")
	month := usage.month(monthKey)
	refetch := month.fetched[id]
	if !refetch && len(month.fetched) >= c.maxFetches {
		return fetchOutcome{status: http.StatusTooManyRequests}
	}
	obs, err := read()
	if isMissingObservation(err) {
		return fetchOutcome{status: http.StatusNotFound}
	}
	if err != nil {
		return fetchOutcome{status: http.StatusInternalServerError, err: fmt.Errorf("read observation: %w", err)}
	}
	if refetch {
		return fetchOutcome{status: http.StatusOK, observation: obs}
	}

	month.fetched[id] = true
	var alert *coverageAlert
	if !month.alerted {
		held, err := total()
		if err != nil {
			log.Printf("[engram] read-only layer: coverage total unavailable: %v", err)
		} else if fetched := len(month.fetched); held > 0 && fetched*100 > alertPercent*held {
			month.alerted = true
			alert = &coverageAlert{Event: "coverage_alert", Customer: c.id, Fetched: fetched, Total: held, Month: monthKey}
		}
	}
	if err := l.save(); err != nil {
		delete(month.fetched, id)
		if alert != nil {
			month.alerted = false
		}
		return fetchOutcome{status: http.StatusServiceUnavailable, err: fmt.Errorf("usage file not written: %w", err)}
	}
	return fetchOutcome{status: http.StatusOK, observation: obs, alert: alert}
}

// save replaces the usage file atomically so a crash never leaves it partial.
func (l *usageLedger) save() error {
	data := usageFileData{Customers: map[string]customerUsageData{}}
	for id, c := range l.customers {
		entry := customerUsageData{Searched: sortedIDs(c.searched), Months: map[string]monthUsageData{}}
		for month, m := range c.months {
			entry.Months[month] = monthUsageData{Fetched: sortedIDs(m.fetched), CoverageAlerted: m.alerted}
		}
		data.Customers[id] = entry
	}
	raw, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(l.path), filepath.Base(l.path)+".tmp-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	_, writeErr := temp.Write(append(raw, '\n'))
	syncErr := temp.Sync()
	closeErr := temp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	if err := os.Rename(tempPath, l.path); err != nil {
		_ = os.Remove(tempPath)
		return err
	}
	return nil
}

func sortedIDs(set map[int64]bool) []int64 {
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}
