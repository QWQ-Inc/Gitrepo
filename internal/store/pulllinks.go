package store

import (
	"context"
	"encoding/json"
	"strings"
)

// PullLink is a credential-free pull address of a repository: a secret
// URL for deploy platforms that can only clone a URL. It serves nothing
// of the repository until an administrator approves it, with the
// confirmation code a pull received while it waited.
type PullLink struct {
	ID         int64
	RepoID     int64
	SecretHash string
	Note       string
	// Branches it serves (empty: all); Tags adds every tag.
	Branches []string
	Tags     bool
	// AllowedIP, when set, is the only client address or network
	// (CIDR) it serves.
	AllowedIP string
	Enabled   bool
	// Code is the confirmation code shown to pulls while it waits for
	// approval (generated at the first pull, renewed when it expires).
	Code   string
	CodeAt int64
	// Requests are the distinct clients that pulled while it waited.
	Requests   []PullRequest
	ApprovedAt int64
	ApprovedBy string
	LastUsedAt int64
	LastIP     string
	CreatedBy  string
	CreatedAt  int64
}

// PullRequest is a client that pulled a waiting pull address.
type PullRequest struct {
	IP    string `json:"ip"`
	Agent string `json:"agent"`
	First int64  `json:"first"`
	Last  int64  `json:"last"`
	Count int    `json:"count"`
}

// Approved reports whether the address serves the repository.
func (l *PullLink) Approved() bool { return l.ApprovedAt != 0 }

const pullLinkCols = `id, repo_id, secret_hash, note, branches, tags, allowed_ip, enabled, code, code_at, requests,
approved_at, approved_by, last_used_at, last_ip, created_by, created_at`

func scanPullLink(sc interface{ Scan(...any) error }) (*PullLink, error) {
	var l PullLink
	var branches, requests string
	var tags, enabled int
	if err := sc.Scan(&l.ID, &l.RepoID, &l.SecretHash, &l.Note, &branches, &tags, &l.AllowedIP, &enabled, &l.Code, &l.CodeAt,
		&requests, &l.ApprovedAt, &l.ApprovedBy, &l.LastUsedAt, &l.LastIP, &l.CreatedBy, &l.CreatedAt); err != nil {
		return nil, wrapErr(err)
	}
	l.Branches, l.Tags, l.Enabled = splitList(branches), tags != 0, enabled != 0
	json.Unmarshal([]byte(requests), &l.Requests)
	return &l, nil
}

func (s *Store) CreatePullLink(ctx context.Context, l *PullLink) error {
	l.CreatedAt = Now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO pull_links (repo_id, secret_hash, note, branches, tags, allowed_ip, enabled, created_by, created_at)
VALUES (?,?,?,?,?,?,?,?,?)`, l.RepoID, l.SecretHash, l.Note, strings.Join(l.Branches, ","), b2i(l.Tags), l.AllowedIP, b2i(l.Enabled), l.CreatedBy, l.CreatedAt)
	if err != nil {
		return wrapErr(err)
	}
	l.ID, _ = res.LastInsertId()
	return nil
}

func (s *Store) GetPullLink(ctx context.Context, id int64) (*PullLink, error) {
	return scanPullLink(s.db.QueryRowContext(ctx, `SELECT `+pullLinkCols+` FROM pull_links WHERE id=?`, id))
}

// GetPullLinkBySecret finds an address by the hash of its secret.
func (s *Store) GetPullLinkBySecret(ctx context.Context, hash string) (*PullLink, error) {
	return scanPullLink(s.db.QueryRowContext(ctx, `SELECT `+pullLinkCols+` FROM pull_links WHERE secret_hash=?`, hash))
}

// ListPullLinks lists the addresses of a repository (repoID 0: all).
func (s *Store) ListPullLinks(ctx context.Context, repoID int64) ([]*PullLink, error) {
	q, args := `SELECT `+pullLinkCols+` FROM pull_links ORDER BY id`, []any{}
	if repoID != 0 {
		q, args = `SELECT `+pullLinkCols+` FROM pull_links WHERE repo_id=? ORDER BY id`, []any{repoID}
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*PullLink
	for rows.Next() {
		l, err := scanPullLink(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// UpdatePullLink saves the settings an administrator changes.
func (s *Store) UpdatePullLink(ctx context.Context, l *PullLink) error {
	res, err := s.db.ExecContext(ctx, `UPDATE pull_links SET note=?, branches=?, tags=?, allowed_ip=?, enabled=? WHERE id=?`,
		l.Note, strings.Join(l.Branches, ","), b2i(l.Tags), l.AllowedIP, b2i(l.Enabled), l.ID)
	if err != nil {
		return wrapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetPullCode replaces the confirmation code old of a waiting address;
// false when it is no longer old (another pull renewed it).
func (s *Store) SetPullCode(ctx context.Context, id int64, old, code string, at int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE pull_links SET code=?, code_at=? WHERE id=? AND approved_at=0 AND code=?`, code, at, id, old)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// maxPullRequests caps the distinct clients remembered for a waiting
// address.
const maxPullRequests = 10

// NotePullRequest records a pull of a waiting address.
func (s *Store) NotePullRequest(ctx context.Context, id int64, ip, agent string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT requests FROM pull_links WHERE id=? AND approved_at=0`, id).Scan(&raw); err != nil {
		return wrapErr(err)
	}
	var reqs []PullRequest
	json.Unmarshal([]byte(raw), &reqs)
	now := Now()
	found := false
	for i := range reqs {
		if reqs[i].IP == ip && reqs[i].Agent == agent {
			reqs[i].Last, reqs[i].Count, found = now, reqs[i].Count+1, true
		}
	}
	if !found && len(reqs) < maxPullRequests {
		reqs = append(reqs, PullRequest{IP: ip, Agent: agent, First: now, Last: now, Count: 1})
	}
	b, _ := json.Marshal(reqs)
	if _, err := tx.ExecContext(ctx, `UPDATE pull_links SET requests=? WHERE id=?`, string(b), id); err != nil {
		return err
	}
	return tx.Commit()
}

// ApprovePullLink activates a waiting address whose code is still code:
// it fails with ErrConflict when the code changed or it was approved.
func (s *Store) ApprovePullLink(ctx context.Context, l *PullLink, code, by string) error {
	l.ApprovedAt, l.ApprovedBy = Now(), by
	res, err := s.db.ExecContext(ctx, `UPDATE pull_links SET approved_at=?, approved_by=?, branches=?, tags=?, allowed_ip=?, code='', enabled=1
WHERE id=? AND approved_at=0 AND code=? AND code<>''`, l.ApprovedAt, by, strings.Join(l.Branches, ","), b2i(l.Tags), l.AllowedIP, l.ID, code)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrConflict
	}
	l.Code, l.Enabled = "", true
	return nil
}

// NotePullUse records a pull of an approved address.
func (s *Store) NotePullUse(ctx context.Context, id int64, ip string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE pull_links SET last_used_at=?, last_ip=? WHERE id=?`, Now(), ip, id)
	return err
}

func (s *Store) DeletePullLink(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM pull_links WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
