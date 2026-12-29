package main

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
)

func (s *Store) mutesContext(ctx context.Context) (map[string]bool, error) {
	rows, err := s.QueryContext(ctx, "SELECT id FROM mutes")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	muted := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		muted[id] = true
	}
	return muted, rows.Err()
}

// Muting never changes checks, visibility, incidents or observation windows.
// Discard queued transitions and align the baseline on both mute and unmute,
// including during maintenance, so unmuting cannot replay a muted transition.
func (s *Store) setMuted(ctx context.Context, id string, muted bool) error {
	s.notificationMu.Lock()
	defer s.notificationMu.Unlock()
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var current bool
	if err = tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM mutes WHERE id=?)", id).Scan(&current); err != nil {
		return err
	}
	if current == muted {
		return tx.Commit()
	}
	if muted {
		_, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO mutes VALUES(?)", id)
		if err == nil {
			_, err = tx.ExecContext(ctx, "DELETE FROM outbox WHERE seq IN (SELECT seq FROM outbox_events WHERE monitor_id=?)", id)
		}
	} else {
		_, err = tx.ExecContext(ctx, "DELETE FROM mutes WHERE id=?", id)
	}
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO alert_states SELECT id,status FROM states WHERE id=?
ON CONFLICT(id) DO UPDATE SET status=excluded.status`, id); err != nil {
		return err
	}
	return tx.Commit()
}

func muteRoutes(mux *http.ServeMux, c Config, s *Store, auth func(http.HandlerFunc) http.HandlerFunc) {
	mux.HandleFunc("PUT /api/mute/{id}", auth(func(w http.ResponseWriter, r *http.Request) {
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if media != "application/json" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			http.Error(w, "JSON same-origin request required", 415)
			return
		}
		id := r.PathValue("id")
		found := false
		for _, m := range c.Monitors {
			if m.ID == id {
				found = true
				break
			}
		}
		if !found {
			http.NotFound(w, r)
			return
		}
		var input struct {
			Muted *bool `json:"muted"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
		dec.DisallowUnknownFields()
		if dec.Decode(&input) != nil || input.Muted == nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "Expected a muted boolean", 400)
			return
		}
		if err := s.setMuted(r.Context(), id, *input.Muted); err != nil {
			http.Error(w, "Storage unavailable", 503)
			return
		}
		writeJSON(w, struct {
			ID    string `json:"id"`
			Muted bool   `json:"muted"`
		}{id, *input.Muted})
	}))
}
