package layers

import (
	"time"

	"github.com/Gentleman-Programming/engram/v3/internal/store"
)

// SuppressionType is the observation type that hides the vendor memory with
// the same topic_key. It is an ordinary observation, so it syncs like any
// other and older Engram versions read it as a normal memory.
const SuppressionType = "vendor-suppression"

// Overlay holds the local memories that override or suppress vendor memories,
// indexed by topic_key, the identity shared across layers.
type Overlay struct {
	overrides  map[string]store.Observation
	suppressed map[string]bool
}

// Resolution is one vendor result after the local overlay: shown as is, or
// replaced by its local Override, which is Stale when the vendor memory
// changed after the override's last update.
type Resolution struct {
	Vendor   SearchEntry
	Override *store.Observation
	Stale    bool
}

// NewOverlay indexes local observations by topic_key. The most recently
// updated memory per key overrides; any vendor-suppression with the key
// suppresses.
func NewOverlay(local []store.Observation) Overlay {
	o := Overlay{overrides: map[string]store.Observation{}, suppressed: map[string]bool{}}
	for _, obs := range local {
		key := topicKey(obs.TopicKey)
		if key == "" {
			continue
		}
		if obs.Type == SuppressionType {
			o.suppressed[key] = true
			continue
		}
		current, ok := o.overrides[key]
		if !ok || newer(obs, current) {
			o.overrides[key] = obs
		}
	}
	return o
}

// Resolve applies the overlay to vendor results in rank order: suppressed
// memories are dropped, overridden ones carry their override. Vendor memories
// without a topic_key are never shadowed.
func (o Overlay) Resolve(vendor []SearchEntry) []Resolution {
	out := make([]Resolution, 0, len(vendor))
	for _, v := range vendor {
		key := topicKey(v.TopicKey)
		if key == "" {
			out = append(out, Resolution{Vendor: v})
			continue
		}
		if o.suppressed[key] {
			continue
		}
		r := Resolution{Vendor: v}
		if local, ok := o.overrides[key]; ok {
			r.Override = &local
			r.Stale = IsStale(v.UpdatedAt, local.UpdatedAt)
		}
		out = append(out, r)
	}
	return out
}

// IsStale reports whether the vendor memory was updated after the local
// override. Unparseable timestamps are never stale, so nothing is flagged on
// data the client cannot read.
func IsStale(vendorUpdatedAt, localUpdatedAt string) bool {
	vendorAt, okVendor := parseTime(vendorUpdatedAt)
	localAt, okLocal := parseTime(localUpdatedAt)
	return okVendor && okLocal && vendorAt.After(localAt)
}

func newer(a, b store.Observation) bool {
	aAt, okA := parseTime(a.UpdatedAt)
	bAt, okB := parseTime(b.UpdatedAt)
	switch {
	case okA && okB && !aAt.Equal(bAt):
		return aAt.After(bAt)
	case okA != okB:
		return okA
	default:
		return a.ID > b.ID
	}
}

// parseTime accepts the layouts Engram stores: SQLite UTC datetimes and RFC 3339.
func parseTime(value string) (time.Time, bool) {
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339Nano} {
		if t, err := time.Parse(layout, value); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func topicKey(key *string) string {
	if key == nil {
		return ""
	}
	return *key
}
