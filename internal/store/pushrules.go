package store

import (
	"context"
	"strings"
)

// PushRule is a named set of push rules for the repositories matching
// Repos. Rules is the JSON form of pushrules.Rules (kept opaque here).
type PushRule struct {
	ID        int64
	Name      string
	Repos     []string
	Rules     string
	Enabled   bool
	CreatedAt int64
	UpdatedAt int64
}

const pushRuleCols = `id, name, repos, rules, enabled, created_at, updated_at`

func scanPushRule(sc interface{ Scan(...any) error }) (*PushRule, error) {
	var r PushRule
	var repos string
	var enabled int
	if err := sc.Scan(&r.ID, &r.Name, &repos, &r.Rules, &enabled, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return nil, wrapErr(err)
	}
	r.Repos, r.Enabled = splitList(repos), enabled != 0
	return &r, nil
}

func (s *Store) ListPushRules(ctx context.Context) ([]*PushRule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+pushRuleCols+` FROM push_rules ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PushRule
	for rows.Next() {
		r, err := scanPushRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) GetPushRule(ctx context.Context, name string) (*PushRule, error) {
	return scanPushRule(s.db.QueryRowContext(ctx, `SELECT `+pushRuleCols+` FROM push_rules WHERE name=?`, name))
}

func (s *Store) CreatePushRule(ctx context.Context, r *PushRule) error {
	r.CreatedAt = Now()
	r.UpdatedAt = r.CreatedAt
	res, err := s.db.ExecContext(ctx, `INSERT INTO push_rules (name, repos, rules, enabled, created_at, updated_at) VALUES (?,?,?,?,?,?)`,
		r.Name, strings.Join(r.Repos, ","), r.Rules, b2i(r.Enabled), r.CreatedAt, r.UpdatedAt)
	if err != nil {
		return wrapErr(err)
	}
	r.ID, _ = res.LastInsertId()
	return nil
}

func (s *Store) UpdatePushRule(ctx context.Context, r *PushRule) error {
	r.UpdatedAt = Now()
	res, err := s.db.ExecContext(ctx, `UPDATE push_rules SET repos=?, rules=?, enabled=?, updated_at=? WHERE id=?`,
		strings.Join(r.Repos, ","), r.Rules, b2i(r.Enabled), r.UpdatedAt, r.ID)
	if err != nil {
		return wrapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeletePushRule(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM push_rules WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
