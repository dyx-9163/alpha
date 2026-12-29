package store

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// ReadSetting distinguishes an absent setting from an unavailable database.
func (s *Store) ReadSetting(key string) (string, error) {
	var value string
	err := s.db.QueryRow(`select value from settings where key=?`, key).Scan(&value)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return value, err
}

func (s *Store) GetSetting(key, fallback string) string {
	var value string
	if err := s.db.QueryRow(`select value from settings where key=?`, key).Scan(&value); err != nil {
		return fallback
	}
	return value
}

func (s *Store) SetSetting(key, value string) error {
	_, err := s.db.Exec(`insert into settings(key,value,updated_at) values(?,?,?)
		on conflict(key) do update set value=excluded.value, updated_at=excluded.updated_at`, key, value, time.Now())
	return err
}

// Only the two panel preferences are writable through PUT /settings.
// A missing field leaves the previous setting untouched.
type PanelSettingsPatch struct {
	Language              *string
	DeploymentConcurrency *int
}

// SavePanelSettings makes the settings and their audit durable in one commit.
// Unchanged values need no page rewrite, but every save still gets an audit.
func (s *Store) SavePanelSettings(ctx context.Context, patch PanelSettingsPatch, actor, message string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	const put = `insert into settings(key,value,updated_at) values(?,?,?)
		on conflict(key) do update set value=excluded.value, updated_at=excluded.updated_at
		where settings.value is not excluded.value`
	now := time.Now()
	if patch.Language != nil {
		if _, err := tx.ExecContext(ctx, put, "language", *patch.Language, now); err != nil {
			return err
		}
	}
	if patch.DeploymentConcurrency != nil {
		if _, err := tx.ExecContext(ctx, put, "deploymentConcurrency", strconv.Itoa(*patch.DeploymentConcurrency), now); err != nil {
			return err
		}
	}
	if err := insertAudit(tx, actor, "settings.update", "panel", "success", message); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeploymentConcurrency(fallback int) int {
	value := s.GetSetting("deploymentConcurrency", fmt.Sprintf("%d", fallback))
	return NormalizeDeploymentConcurrency(value, fallback)
}

func NormalizeDeploymentConcurrency(value string, fallback int) int {
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		n = fallback
	}
	if n < 1 {
		return 1
	}
	if n > 20 {
		return 20
	}
	return n
}
