package server

import (
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/qwq-inc/gitrepo/internal/auth"
	"github.com/qwq-inc/gitrepo/internal/gitserve"
	"github.com/qwq-inc/gitrepo/internal/store"
)

// Credential-free pull addresses (see gitserve/pulllink.go): created per
// repository, activated by an administrator with the confirmation code a
// pull received, then adjustable (branches, tags, network) or revocable.

func (s *Server) registerPullLinkAPI(mux *http.ServeMux) {
	h := func(pattern string, fn http.HandlerFunc) { mux.HandleFunc(pattern, s.requireAdmin(fn)) }
	h("GET /api/pull-links", s.apiListPullLinks)
	h("GET /api/repos/{org}/{name}/pull-links", s.apiListPullLinks)
	h("POST /api/repos/{org}/{name}/pull-links", s.apiCreatePullLink)
	h("PATCH /api/pull-links/{id}", s.apiUpdatePullLink)
	h("POST /api/pull-links/{id}/approve", s.apiApprovePullLink)
	h("DELETE /api/pull-links/{id}", s.apiDeletePullLink)
}

type pullRequestOut struct {
	IP    string     `json:"ip"`
	Agent string     `json:"agent"`
	First *time.Time `json:"first"`
	Last  *time.Time `json:"last"`
	Count int        `json:"count"`
}

type pullLinkOut struct {
	ID        int64    `json:"id"`
	Repo      string   `json:"repo"`
	Note      string   `json:"note"`
	Branches  []string `json:"branches"`
	Tags      bool     `json:"tags"`
	AllowedIP string   `json:"allowed_ip"`
	Enabled   bool     `json:"enabled"`
	// State: waiting (for a first pull), pending (pulled; approve with
	// the code), active, disabled.
	State       string           `json:"state"`
	Code        string           `json:"code,omitempty"`
	CodeExpires *time.Time       `json:"code_expires,omitempty"`
	Requests    []pullRequestOut `json:"requests"`
	ApprovedAt  *time.Time       `json:"approved_at"`
	ApprovedBy  string           `json:"approved_by,omitempty"`
	LastUsedAt  *time.Time       `json:"last_used_at"`
	LastIP      string           `json:"last_ip,omitempty"`
	CreatedBy   string           `json:"created_by,omitempty"`
	CreatedAt   *time.Time       `json:"created_at"`
	// URL is returned once, when the address is created.
	URL string `json:"url,omitempty"`
}

func codeValid(l *store.PullLink) bool {
	return l.Code != "" && time.Since(time.UnixMilli(l.CodeAt)) < gitserve.PullCodeTTL
}

func toPullLinkOut(l *store.PullLink, slug string) pullLinkOut {
	out := pullLinkOut{ID: l.ID, Repo: slug, Note: l.Note, Branches: l.Branches, Tags: l.Tags, AllowedIP: l.AllowedIP,
		Enabled: l.Enabled, Requests: []pullRequestOut{}, ApprovedAt: ts(l.ApprovedAt), ApprovedBy: l.ApprovedBy,
		LastUsedAt: ts(l.LastUsedAt), LastIP: l.LastIP, CreatedBy: l.CreatedBy, CreatedAt: ts(l.CreatedAt)}
	if out.Branches == nil {
		out.Branches = []string{}
	}
	switch {
	case !l.Enabled:
		out.State = "disabled"
	case l.Approved():
		out.State = "active"
	case codeValid(l):
		out.State = "pending"
	default:
		out.State = "waiting"
	}
	if !l.Approved() && codeValid(l) {
		out.Code = l.Code
		out.CodeExpires = ts(time.UnixMilli(l.CodeAt).Add(gitserve.PullCodeTTL).UnixMilli())
	}
	if !l.Approved() {
		for _, q := range l.Requests {
			out.Requests = append(out.Requests, pullRequestOut{IP: q.IP, Agent: q.Agent, First: ts(q.First), Last: ts(q.Last), Count: q.Count})
		}
	}
	return out
}

func (s *Server) apiListPullLinks(w http.ResponseWriter, r *http.Request) {
	var repoID int64
	if org := r.PathValue("org"); org != "" {
		repo, err := s.repoFromPath(r)
		if err != nil {
			s.fail(w, err)
			return
		}
		repoID = repo.ID
	}
	links, err := s.store.ListPullLinks(r.Context(), repoID)
	if err != nil {
		s.fail(w, err)
		return
	}
	slugs := map[int64]string{}
	out := []pullLinkOut{}
	for _, l := range links {
		if _, ok := slugs[l.RepoID]; !ok {
			if repo, err := s.store.GetRepo(r.Context(), l.RepoID); err == nil {
				slugs[l.RepoID] = repo.Slug
			}
		}
		out = append(out, toPullLinkOut(l, slugs[l.RepoID]))
	}
	writeJSON(w, http.StatusOK, out)
}

func cleanBranches(in []string) ([]string, error) {
	out := []string{}
	seen := map[string]bool{}
	for _, b := range in {
		for _, x := range strings.Split(b, ",") {
			x = strings.TrimPrefix(strings.TrimSpace(x), "refs/heads/")
			if x == "" || seen[x] {
				continue
			}
			if !gitserve.ValidBranchName(x) {
				return nil, badRequest("invalid branch name %q", x)
			}
			seen[x] = true
			out = append(out, x)
		}
	}
	return out, nil
}

func cleanAllowedIP(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	if p, err := netip.ParsePrefix(s); err == nil {
		return p.Masked().String(), nil
	}
	if a, err := netip.ParseAddr(s); err == nil {
		return a.Unmap().String(), nil
	}
	return "", badRequest("allowed_ip must be an IP address or a network such as 203.0.113.0/24")
}

func (s *Server) apiCreatePullLink(w http.ResponseWriter, r *http.Request) {
	repo, err := s.repoFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in struct {
		Note     string   `json:"note"`
		Branches []string `json:"branches"`
		Tags     bool     `json:"tags"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	in.Note = strings.TrimSpace(in.Note)
	if len([]rune(in.Note)) > 200 {
		s.fail(w, badRequest("the note is too long"))
		return
	}
	branches, err := cleanBranches(in.Branches)
	if err != nil {
		s.fail(w, err)
		return
	}
	p, _ := s.auth.FromRequest(r)
	secret := gitserve.NewPullSecret()
	l := &store.PullLink{RepoID: repo.ID, SecretHash: gitserve.HashPullSecret(secret), Note: in.Note, Branches: branches, Tags: in.Tags, Enabled: true}
	if p != nil {
		l.CreatedBy = p.Name
	}
	if err := s.store.CreatePullLink(r.Context(), l); err != nil {
		s.fail(w, err)
		return
	}
	out := toPullLinkOut(l, repo.Slug)
	out.URL = gitserve.PullURL(s.cfg.PublicURL, secret, repo.Slug)
	noteAudit(r, "pull address %d for %s (%s); waiting for a pull and approval", l.ID, repo.Slug, describePull(l))
	writeJSON(w, http.StatusCreated, out)
}

func describePull(l *store.PullLink) string {
	parts := []string{"all branches"}
	if len(l.Branches) > 0 {
		parts[0] = "branches " + strings.Join(l.Branches, ", ")
	}
	if l.Tags {
		parts = append(parts, "tags")
	}
	if l.AllowedIP != "" {
		parts = append(parts, "only from "+l.AllowedIP)
	}
	return strings.Join(parts, ", ")
}

func (s *Server) pullLinkFromPath(r *http.Request) (*store.PullLink, *store.Repo, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, nil, badRequest("invalid id")
	}
	l, err := s.store.GetPullLink(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil, &apiError{status: http.StatusNotFound, err: errors.New("pull address not found")}
	}
	if err != nil {
		return nil, nil, err
	}
	repo, err := s.store.GetRepo(r.Context(), l.RepoID)
	if err != nil {
		return nil, nil, err
	}
	return l, repo, nil
}

func (s *Server) apiUpdatePullLink(w http.ResponseWriter, r *http.Request) {
	l, repo, err := s.pullLinkFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in struct {
		Note      *string   `json:"note"`
		Branches  *[]string `json:"branches"`
		Tags      *bool     `json:"tags"`
		AllowedIP *string   `json:"allowed_ip"`
		Enabled   *bool     `json:"enabled"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.Note != nil {
		if l.Note = strings.TrimSpace(*in.Note); len([]rune(l.Note)) > 200 {
			s.fail(w, badRequest("the note is too long"))
			return
		}
	}
	if in.Branches != nil {
		if l.Branches, err = cleanBranches(*in.Branches); err != nil {
			s.fail(w, err)
			return
		}
	}
	if in.Tags != nil {
		l.Tags = *in.Tags
	}
	if in.AllowedIP != nil {
		if l.AllowedIP, err = cleanAllowedIP(*in.AllowedIP); err != nil {
			s.fail(w, err)
			return
		}
	}
	if in.Enabled != nil {
		l.Enabled = *in.Enabled
	}
	if err := s.store.UpdatePullLink(r.Context(), l); err != nil {
		s.fail(w, err)
		return
	}
	s.gitsrv.RemovePullStubs(l.ID) // the stand-in lists the branches
	noteAuditRepo(r, repo.Slug)
	noteAudit(r, "pull address %d of %s: %s, enabled %t", l.ID, repo.Slug, describePull(l), l.Enabled)
	writeJSON(w, http.StatusOK, toPullLinkOut(l, repo.Slug))
}

// apiApprovePullLink activates a waiting address with the confirmation
// code its pull received. People signed in with a password confirm it.
func (s *Server) apiApprovePullLink(w http.ResponseWriter, r *http.Request) {
	l, repo, err := s.pullLinkFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in struct {
		Code      string    `json:"code"`
		Repo      string    `json:"repo"`
		Branches  *[]string `json:"branches"`
		Tags      *bool     `json:"tags"`
		AllowedIP string    `json:"allowed_ip"`
		Password  string    `json:"password"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if l.Approved() {
		s.fail(w, &apiError{status: http.StatusConflict, err: errors.New("this pull address is already approved")})
		return
	}
	if in.Repo != "" && in.Repo != repo.Slug {
		s.fail(w, badRequest("this pull address belongs to %s, not %s", repo.Slug, in.Repo))
		return
	}
	if !codeValid(l) {
		s.fail(w, badRequest("no pull has arrived yet (or its code expired): pull the address once, then use the confirmation code it shows"))
		return
	}
	p, err := s.auth.FromRequest(r)
	if err != nil || p == nil {
		s.fail(w, &apiError{status: http.StatusUnauthorized, err: errors.New("sign in again")})
		return
	}
	if err := s.confirmPassword(r, p, in.Password); err != nil {
		s.fail(w, err)
		return
	}
	if in.Branches != nil {
		if l.Branches, err = cleanBranches(*in.Branches); err != nil {
			s.fail(w, err)
			return
		}
	}
	if in.Tags != nil {
		l.Tags = *in.Tags
	}
	if l.AllowedIP, err = cleanAllowedIP(in.AllowedIP); err != nil {
		s.fail(w, err)
		return
	}
	code := gitserve.NormalizePullCode(in.Code)
	sources := make([]string, 0, len(l.Requests))
	for _, q := range l.Requests {
		sources = append(sources, q.IP)
	}
	if err := s.store.ApprovePullLink(r.Context(), l, code, p.Name); err != nil {
		if errors.Is(err, store.ErrConflict) {
			err = badRequest("the confirmation code is wrong")
		}
		s.fail(w, err)
		return
	}
	s.gitsrv.RemovePullStubs(l.ID)
	noteAuditRepo(r, repo.Slug)
	noteAudit(r, "approved pull address %d of %s (%s); pulled before from %s", l.ID, repo.Slug, describePull(l), strings.Join(sources, ", "))
	writeJSON(w, http.StatusOK, toPullLinkOut(l, repo.Slug))
}

// confirmPassword asks people signed in with a password to enter it again
// before a sensitive change (tokens and single sign-on have no password).
func (s *Server) confirmPassword(r *http.Request, p *auth.Principal, password string) error {
	if p.UserID == 0 {
		return nil
	}
	if password == "" {
		return &apiError{status: http.StatusForbidden, err: errors.New("enter your password to confirm")}
	}
	u, err := s.store.GetUserByID(r.Context(), p.UserID)
	if err != nil {
		return err
	}
	if _, err := s.auth.Password(r.Context(), u.Username, password, s.clientAddr(r)); err != nil {
		if errors.Is(err, auth.ErrLocked) {
			return &apiError{status: http.StatusTooManyRequests, err: err}
		}
		return &apiError{status: http.StatusForbidden, err: errors.New("the password is wrong")}
	}
	return nil
}

func (s *Server) apiDeletePullLink(w http.ResponseWriter, r *http.Request) {
	l, repo, err := s.pullLinkFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.store.DeletePullLink(r.Context(), l.ID); err != nil {
		s.fail(w, err)
		return
	}
	s.gitsrv.RemovePullStubs(l.ID)
	noteAuditRepo(r, repo.Slug)
	noteAudit(r, "pull address %d of %s (%s)", l.ID, repo.Slug, describePull(l))
	w.WriteHeader(http.StatusNoContent)
}
