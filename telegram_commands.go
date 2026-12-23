package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type telegramUpdate struct {
	ID      int64 `json:"update_id"`
	Message *struct {
		Date int64  `json:"date"`
		Text string `json:"text"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
	} `json:"message"`
}

// Read one consistent snapshot, including private monitors only for the owner chat.
func (s *Store) telegramStatus(ctx context.Context, c Config, now time.Time) (string, error) {
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	type downCheck struct {
		name  string
		since int64
	}
	down := []downCheck{}
	counts := map[string]int{}
	total := 0
	for _, m := range c.Monitors {
		var hidden bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM snoozes WHERE id=?)`, m.ID).Scan(&hidden); err != nil {
			return "", err
		}
		if hidden {
			continue
		}
		total++
		status := "unknown"
		var since int64
		err = tx.QueryRowContext(ctx, `SELECT status,coalesce((SELECT down_since FROM observation_windows WHERE id=states.id),0) FROM states WHERE id=?`, m.ID).Scan(&status, &since)
		if err != nil && err != sql.ErrNoRows {
			return "", err
		}
		var maintenance bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM maintenance WHERE monitor_id=? AND starts_at<=? AND coalesce(completed_at,expires_at)>?)`, m.ID, now.Unix(), now.Unix()).Scan(&maintenance)
		if err != nil {
			return "", err
		}
		if maintenance {
			status = "maintenance"
		}
		if status != "up" && status != "down" && status != "maintenance" {
			status = "unknown"
		}
		counts[status]++
		if status == "down" {
			down = append(down, downCheck{m.Name, since})
		}
	}
	clock, err := c.Telegram.alertClock()
	if err != nil {
		return "", err
	}
	stamp := now.In(clock.Location).Format("02.01.2006 15:04:05 MST")
	if clock.Label != "" {
		stamp = now.In(clock.Location).Format("02.01.2006 15:04:05") + " " + clock.Label
	}
	body := fmt.Sprintf("Watchlight status · %s\nTotal: %d\n✅ Up: %d\n🔴 Down: %d\n❔ Unknown: %d\n🔧 Maintenance: %d", stamp, total, counts["up"], counts["down"], counts["unknown"], counts["maintenance"])
	sort.Slice(down, func(i, j int) bool {
		if down[i].since == down[j].since {
			return down[i].name < down[j].name
		}
		return down[i].since > down[j].since
	})
	if len(down) == 0 {
		return body + "\n\nNo checks are currently down.", nil
	}
	body += "\n\nMost recent down checks (currently down):"
	for i, d := range down[:min(5, len(down))] {
		name := telegramText(strings.Join(strings.Fields(d.name), " "), 350)
		since := "time unavailable"
		if d.since > 0 {
			since = time.Unix(d.since, 0).In(clock.Location).Format("02.01.2006 15:04:05")
		}
		body += fmt.Sprintf("\n%d. %s · down since %s", i+1, name, since)
	}
	return body, nil
}

func statusRequested(u telegramUpdate, chat, username string, now int64) bool {
	m := u.Message
	if m == nil || m.Chat.Type != "private" || strconv.FormatInt(m.Chat.ID, 10) != chat || m.Date < now-300 || m.Date > now+30 {
		return false
	}
	command := strings.Fields(m.Text)
	if len(command) != 1 {
		return false
	}
	if command[0] == "/status" {
		return true
	}
	return username != "" && strings.EqualFold(command[0], "/status@"+username)
}

// Persist acknowledgement and one coalesced reply atomically. Repeated commands
// cannot grow the queue, and replies use the alert worker's shared delivery budget.
func (s *Store) acceptTelegramUpdates(ctx context.Context, c Config, updates []telegramUpdate, chat, username string, now time.Time) error {
	var offset int64
	var raw string
	err := s.QueryRowContext(ctx, "SELECT value FROM metadata WHERE key='telegram_update_offset'").Scan(&raw)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == nil {
		if err = json.Unmarshal([]byte(raw), &offset); err != nil {
			return err
		}
	}
	requested := false
	for _, u := range updates {
		if u.ID < offset {
			continue
		}
		offset = u.ID + 1
		requested = requested || statusRequested(u, chat, username, now.Unix())
	}
	var body string
	if requested {
		body, err = s.telegramStatus(ctx, c, now)
		if err != nil {
			return err
		}
	}
	tx, err := s.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "INSERT INTO metadata VALUES('telegram_update_offset',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", strconv.FormatInt(offset, 10)); err != nil {
		return err
	}
	if requested {
		if _, err = tx.ExecContext(ctx, "INSERT INTO metadata VALUES('telegram_status_reply',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value", body); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func runTelegramCommands(ctx context.Context, c Config, s *Store) {
	if c.Telegram.TokenEnv == "" {
		return
	}
	client := newTelegramClient(c.Telegram.RelayAddress)
	defer client.CloseIdleConnections()
	token, _ := secret(c.Telegram.TokenEnv)
	chat, _ := secret(c.Telegram.ChatIDEnv)
	var me struct {
		Username string `json:"username"`
	}
	delay := time.Second
	for ctx.Err() == nil {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		err := func() error {
			callCtx, cancel := context.WithTimeout(ctx, 35*time.Second)
			defer cancel()
			if me.Username == "" {
				return telegramResultUsing(callCtx, client, token, "getMe", url.Values{}, &me)
			}
			var offset int64
			var raw string
			err := s.QueryRowContext(callCtx, "SELECT value FROM metadata WHERE key='telegram_update_offset'").Scan(&raw)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == nil {
				if err = json.Unmarshal([]byte(raw), &offset); err != nil {
					return err
				}
			}
			form := url.Values{"offset": {strconv.FormatInt(offset, 10)}, "timeout": {"25"}, "limit": {"100"}, "allowed_updates": {`["message"]`}}
			var updates []telegramUpdate
			if err = telegramResultUsing(callCtx, client, token, "getUpdates", form, &updates); err != nil {
				return err
			}
			return s.acceptTelegramUpdates(callCtx, c, updates, chat, me.Username, time.Now())
		}()
		delay = 3 * time.Second
		if err != nil {
			delay = time.Minute
			var te *telegramError
			if errors.As(err, &te) && te.RetryAfter > 60 {
				delay = time.Duration(te.RetryAfter) * time.Second
			}
			log.Print("Telegram command polling unavailable; retry scheduled")
		}
	}
}
