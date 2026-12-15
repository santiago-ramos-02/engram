package store

import (
	"context"
	"encoding/base64"
	"errors"
	"strconv"
	"strings"
	"time"
)

const MaxObservationPageSize = 2000

var ErrObservationPage = errors.New("invalid observation cursor, page size or activity date")

// ObservationHeader omits memory bodies. Only session summaries carry a short preview.
type ObservationHeader struct {
	ID            int64   `json:"id"`
	SyncID        string  `json:"sync_id"`
	SessionID     string  `json:"session_id"`
	Type          string  `json:"type"`
	Title         string  `json:"title"`
	Project       *string `json:"project,omitempty"`
	Scope         string  `json:"scope"`
	TopicKey      *string `json:"topic_key,omitempty"`
	RevisionCount int     `json:"revision_count"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
	Content       string  `json:"content,omitempty"`
}

type ObservationPage struct {
	Observations []ObservationHeader `json:"observations"`
	NextCursor   string              `json:"next_cursor,omitempty"`
	Activity     []ObservationDay    `json:"activity,omitempty"`
}

type ObservationDay struct {
	Day     string  `json:"day"`
	Project *string `json:"project"`
	Count   int     `json:"count"`
}

func (s *Store) observationActivity(ctx context.Context, filter string, args []any, since string) ([]ObservationDay, error) {
	if _, err := time.Parse(time.DateOnly, since); err != nil {
		return nil, ErrObservationPage
	}
	rows, err := s.queryItContextHook(ctx, `SELECT substr(created_at,1,10), project, count(*) FROM observations o `+filter+
		` AND created_at >= ? GROUP BY 1, 2 ORDER BY 1 DESC, 2`, append(args, since)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []ObservationDay
	for rows.Next() {
		var entry ObservationDay
		if err := rows.Scan(&entry.Day, &entry.Project, &entry.Count); err != nil {
			return nil, err
		}
		result = append(result, entry)
	}
	return result, rows.Err()
}

// ObservationPage uses the same ordering as RecentObservations. Carry the sort
// keys themselves so deleting the boundary row cannot invalidate the next read.
func (s *Store) ObservationPage(ctx context.Context, project, scope string, limit int, cursor, activitySince string) (ObservationPage, error) {
	if limit < 1 || limit > MaxObservationPageSize || len(cursor) > 80 {
		return ObservationPage{}, ErrObservationPage
	}
	project, _ = NormalizeProject(project)
	const stamp = "coalesce(datetime(o.created_at), '')"
	filter := "WHERE o.deleted_at IS NULL"
	var args []any
	if project != "" {
		filter += " AND LOWER(o.project) = ?"
		args = append(args, project)
	}
	if scope != "" {
		filter += " AND o.scope = ?"
		args = append(args, normalizeScope(scope))
	}
	page := ObservationPage{Observations: make([]ObservationHeader, 0, limit)}
	if activitySince != "" {
		activity, err := s.observationActivity(ctx, filter, args, activitySince)
		if err != nil {
			return ObservationPage{}, err
		}
		page.Activity = activity
	}
	query := `SELECT id, ifnull(sync_id,''), session_id, type, title, project, scope, topic_key, revision_count,
		created_at, updated_at, CASE WHEN type = 'session_summary' THEN substr(content, 1, 1200) ELSE '' END, ` + stamp + `
		FROM observations o ` + filter
	if cursor != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(cursor)
		date, key, ok := strings.Cut(string(decoded), "|")
		id, idErr := strconv.ParseInt(key, 10, 64)
		_, dateErr := time.Parse(time.DateTime, date)
		if err != nil || !ok || idErr != nil || id <= 0 || (date != "" && dateErr != nil) {
			return ObservationPage{}, ErrObservationPage
		}
		query += " AND (" + stamp + ", o.id) < (?, ?)"
		args = append(args, date, id)
	}
	query += " ORDER BY " + stamp + " DESC, o.id DESC LIMIT ?"
	rows, err := s.queryItContextHook(ctx, query, append(args, limit+1)...)
	if err != nil {
		return ObservationPage{}, err
	}
	defer rows.Close()
	var date string
	for rows.Next() {
		if len(page.Observations) == limit {
			last := page.Observations[limit-1]
			page.NextCursor = base64.RawURLEncoding.EncodeToString([]byte(date + "|" + strconv.FormatInt(last.ID, 10)))
			break
		}
		var o ObservationHeader
		if err := rows.Scan(&o.ID, &o.SyncID, &o.SessionID, &o.Type, &o.Title, &o.Project, &o.Scope, &o.TopicKey, &o.RevisionCount, &o.CreatedAt, &o.UpdatedAt, &o.Content, &date); err != nil {
			return ObservationPage{}, err
		}
		page.Observations = append(page.Observations, o)
	}
	return page, rows.Err()
}
