package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/qwq-inc/gitrepo/internal/auth"
	"github.com/qwq-inc/gitrepo/internal/gitserve"
	"github.com/qwq-inc/gitrepo/internal/pushrules"
	"github.com/qwq-inc/gitrepo/internal/store"
)

// Push rules: named rule sets (commit messages, branch and tag names,
// author e-mails, forbidden files, secrets, file sizes) for the
// repositories matching their patterns. The hub's pre-receive hook
// enforces them on every push; mirrors only receive what it accepted.
// Developers' clones can check the same rules before pushing (gr hooks
// install), reading them from /api/repos/{org}/{name}/push-rules.

func (s *Server) registerPushRuleAPI(mux *http.ServeMux) {
	h := func(pattern string, fn http.HandlerFunc) { mux.HandleFunc(pattern, s.requireAdmin(fn)) }
	h("GET /api/push-rules", s.apiListPushRules)
	h("POST /api/push-rules", s.apiCreatePushRule)
	h("GET /api/push-rules/{name}", s.apiGetPushRule)
	h("PATCH /api/push-rules/{name}", s.apiUpdatePushRule)
	h("DELETE /api/push-rules/{name}", s.apiDeletePushRule)
	// Anyone who can read the repository may read the rules that apply
	// to it (to check commits before pushing).
	mux.HandleFunc("GET /api/repos/{org}/{name}/push-rules", s.repoAccess(false, s.apiRepoPushRules))
}

type pushRuleOut struct {
	Name      string          `json:"name"`
	Repos     []string        `json:"repos"`
	Rules     pushrules.Rules `json:"rules"`
	Summary   []string        `json:"summary"`
	Enabled   bool            `json:"enabled"`
	UpdatedAt *time.Time      `json:"updated_at"`
}

func toPushRuleOut(r *store.PushRule) pushRuleOut {
	out := pushRuleOut{Name: r.Name, Repos: r.Repos, Enabled: r.Enabled, UpdatedAt: ts(r.UpdatedAt)}
	if len(out.Repos) == 0 {
		out.Repos = []string{"*"}
	}
	json.Unmarshal([]byte(r.Rules), &out.Rules)
	out.Summary = out.Rules.Describe()
	return out
}

func (s *Server) apiListPushRules(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.ListPushRules(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	out := []pushRuleOut{}
	for _, p := range list {
		out = append(out, toPushRuleOut(p))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) pushRuleFromPath(r *http.Request) (*store.PushRule, error) {
	p, err := s.store.GetPushRule(r.Context(), r.PathValue("name"))
	if errors.Is(err, store.ErrNotFound) {
		return nil, &apiError{status: http.StatusNotFound, err: errors.New("push rule not found")}
	}
	return p, err
}

func (s *Server) apiGetPushRule(w http.ResponseWriter, r *http.Request) {
	p, err := s.pushRuleFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toPushRuleOut(p))
}

// pushRuleIn is the body of create and update; on update, absent fields
// keep their value. Rules replaces the whole rule set when present.
type pushRuleIn struct {
	Name    string           `json:"name"`
	Repos   *[]string        `json:"repos"`
	Rules   *pushrules.Rules `json:"rules"`
	Enabled *bool            `json:"enabled"`
}

func (in *pushRuleIn) apply(p *store.PushRule) error {
	if in.Repos != nil {
		repos, err := auth.ParseRepoPatterns(strings.Join(*in.Repos, ","))
		if err != nil {
			return badRequest("%v", err)
		}
		p.Repos = repos
	}
	if len(p.Repos) == 0 {
		p.Repos = []string{"*"}
	}
	if in.Rules != nil {
		rules := *in.Rules
		for _, f := range []*string{&rules.MessageRegex, &rules.MessageDenyRegex, &rules.BranchRegex, &rules.TagRegex, &rules.AuthorEmailRegex, &rules.FileDenyRegex} {
			*f = strings.TrimSpace(*f)
		}
		if err := rules.Validate(); err != nil {
			return badRequest("%v", err)
		}
		b, _ := json.Marshal(rules)
		p.Rules = string(b)
	}
	if p.Rules == "" {
		return badRequest("rules are required")
	}
	if in.Enabled != nil {
		p.Enabled = *in.Enabled
	}
	return nil
}

func (s *Server) apiCreatePushRule(w http.ResponseWriter, r *http.Request) {
	var in pushRuleIn
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if !validName(in.Name) {
		s.fail(w, badRequest("name is required (letters, digits, '-', '_', '.')"))
		return
	}
	p := &store.PushRule{Name: in.Name, Enabled: true}
	if err := in.apply(p); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.store.CreatePushRule(r.Context(), p); err != nil {
		if errors.Is(err, store.ErrConflict) {
			err = &apiError{status: http.StatusConflict, err: errors.New("a push rule with this name exists")}
		}
		s.fail(w, err)
		return
	}
	out := toPushRuleOut(p)
	noteAudit(r, "push rule %s for %s: %s", p.Name, strings.Join(p.Repos, ","), strings.Join(out.Summary, "; "))
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) apiUpdatePushRule(w http.ResponseWriter, r *http.Request) {
	p, err := s.pushRuleFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in pushRuleIn
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.Name != "" && in.Name != p.Name {
		s.fail(w, badRequest("a push rule cannot be renamed"))
		return
	}
	if err := in.apply(p); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.store.UpdatePushRule(r.Context(), p); err != nil {
		s.fail(w, err)
		return
	}
	out := toPushRuleOut(p)
	noteAudit(r, "push rule %s for %s, enabled %t: %s", p.Name, strings.Join(p.Repos, ","), p.Enabled, strings.Join(out.Summary, "; "))
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiDeletePushRule(w http.ResponseWriter, r *http.Request) {
	p, err := s.pushRuleFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.store.DeletePushRule(r.Context(), p.ID); err != nil {
		s.fail(w, err)
		return
	}
	noteAudit(r, "push rule %s for %s", p.Name, strings.Join(p.Repos, ","))
	w.WriteHeader(http.StatusNoContent)
}

// apiRepoPushRules returns the rule sets that apply to a repository.
func (s *Server) apiRepoPushRules(w http.ResponseWriter, r *http.Request, repo *store.Repo) {
	sets, err := gitserve.PushRuleSets(r.Context(), s.store, repo.Slug)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"repository": repo.Slug, "sets": sets})
}

// pushRulesFor names the rule sets that apply to slug (repository page).
func (s *Server) pushRulesFor(r *http.Request, slug string) []string {
	sets, err := gitserve.PushRuleSets(r.Context(), s.store, slug)
	if err != nil {
		return nil
	}
	var names []string
	for _, set := range sets {
		names = append(names, set.Name)
	}
	return names
}
