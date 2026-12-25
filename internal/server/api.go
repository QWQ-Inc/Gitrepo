package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/qwq-inc/gitrepo/internal/auth"
	"github.com/qwq-inc/gitrepo/internal/config"
	"github.com/qwq-inc/gitrepo/internal/provider"
	"github.com/qwq-inc/gitrepo/internal/registry"
	"github.com/qwq-inc/gitrepo/internal/store"
	"github.com/qwq-inc/gitrepo/internal/syncer"
)

func (s *Server) registerAPI(mux *http.ServeMux) {
	h := func(pattern string, fn http.HandlerFunc) { mux.HandleFunc(pattern, s.requireAdmin(fn)) }

	h("GET /api/targets", s.apiListTargets)
	h("POST /api/targets", s.apiCreateTarget)
	h("GET /api/targets/{name}", s.apiGetTarget)
	h("PATCH /api/targets/{name}", s.apiUpdateTarget)
	h("DELETE /api/targets/{name}", s.apiDeleteTarget)
	h("POST /api/targets/{name}/check", s.apiCheckTarget)

	h("GET /api/bindings", s.apiListBindings)
	h("POST /api/bindings", s.apiCreateBinding)
	h("DELETE /api/bindings/{id}", s.apiDeleteBinding)

	h("GET /api/repos", s.apiListRepos)
	h("POST /api/repos", s.apiCreateRepo)
	h("GET /api/repos/{org}/{name}", s.apiGetRepo)
	h("DELETE /api/repos/{org}/{name}", s.apiDeleteRepo)
	h("PATCH /api/repos/{org}/{name}", s.apiUpdateRepo)
	h("POST /api/repos/{org}/{name}/remotes", s.apiAddRemote)
	h("PATCH /api/repos/{org}/{name}/remotes/{id}", s.apiUpdateRemote)
	h("DELETE /api/repos/{org}/{name}/remotes/{id}", s.apiDeleteRemote)
	h("POST /api/repos/{org}/{name}/sync", s.apiSync)
	h("GET /api/repos/{org}/{name}/runs", s.apiRuns)
	h("POST /api/repos/{org}/{name}/import", s.apiImport)

	h("GET /api/tokens", s.apiListTokens)
	h("POST /api/tokens", s.apiCreateToken)
	h("DELETE /api/tokens/{id}", s.apiDeleteToken)
	h("POST /api/tokens/{id}/rotate", s.apiRotateToken)
	h("DELETE /api/tokens/{id}/previous", s.apiEndTokenGrace)

	h("GET /api/status", s.apiListRepos)
	s.registerWebhookAPI(h)
	s.registerSSHAPI(h)
	s.registerBackupAPI(h)
	s.registerAuditAPI(h)
	s.registerDoctorAPI(h)
	s.registerProtectAPI(h)
	s.registerDeployAPI(h)
}

func (s *Server) requireAdmin(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.auth.FromRequest(r)
		if errors.Is(err, auth.ErrLocked) {
			writeErr(w, http.StatusTooManyRequests, err)
			return
		}
		if err != nil || p == nil {
			w.Header().Set("WWW-Authenticate", `Bearer realm="gitrepo"`)
			writeErr(w, http.StatusUnauthorized, errors.New("admin token required"))
			return
		}
		next := fn
		if !p.IsAdmin() {
			next = func(w http.ResponseWriter, r *http.Request) {
				writeErr(w, http.StatusForbidden, errors.New("admin scope required"))
			}
		}
		if audited(r) {
			next = s.withAudit(p, next)
		}
		next(w, r)
	}
}

// ------------------------------------------------------------------ helpers

type apiError struct {
	status int
	err    error
}

func (e *apiError) Error() string { return e.err.Error() }

func badRequest(format string, args ...any) error {
	return &apiError{status: http.StatusBadRequest, err: fmt.Errorf(format, args...)}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]string{"error": err.Error()})
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		writeErr(w, ae.status, ae.err)
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, store.ErrConflict):
		writeErr(w, http.StatusConflict, err)
	default:
		s.log.Error("api error", "err", err)
		writeErr(w, http.StatusInternalServerError, err)
	}
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return badRequest("invalid JSON body: %v", err)
	}
	return nil
}

func ts(ms int64) *time.Time {
	if ms == 0 {
		return nil
	}
	t := store.ToTime(ms).UTC()
	return &t
}

// ------------------------------------------------------------------ targets

type credIn struct {
	Kind          string `json:"kind"`
	Username      string `json:"username"`
	Secret        string `json:"secret"`
	SSHKnownHosts string `json:"ssh_known_hosts"`
	// GitHub App: Secret is the App's private key (PEM).
	AppID          string `json:"app_id"`
	InstallationID string `json:"installation_id"`
}

type targetIn struct {
	Name        *string `json:"name"`
	Provider    *string `json:"provider"`
	BaseURL     *string `json:"base_url"`
	APIURL      *string `json:"api_url"`
	Namespace   *string `json:"namespace"`
	URLTemplate *string `json:"url_template"`
	Visibility  *string `json:"visibility"`
	AutoCreate  *bool   `json:"auto_create"`
	MaxFileSize *int64  `json:"max_file_size"`
	MaxLFSSize  *int64  `json:"max_lfs_object_size"`
	Credential  *credIn `json:"credential"`
	ExpiresAt   *string `json:"expires_at"`
}

// fields names the settings a request changes (never their values: the
// credential is secret). Used for the audit log.
func (in *targetIn) fields() []string {
	var f []string
	add := func(set bool, name string) {
		if set {
			f = append(f, name)
		}
	}
	add(in.Provider != nil, "provider")
	add(in.BaseURL != nil, "base_url")
	add(in.APIURL != nil, "api_url")
	add(in.Namespace != nil, "namespace")
	add(in.URLTemplate != nil, "url_template")
	add(in.Visibility != nil, "visibility")
	add(in.AutoCreate != nil, "auto_create")
	add(in.MaxFileSize != nil, "max_file_size")
	add(in.MaxLFSSize != nil, "max_lfs_object_size")
	add(in.Credential != nil, "credential")
	add(in.ExpiresAt != nil, "expires_at")
	if len(f) == 0 {
		f = append(f, "nothing")
	}
	return f
}

func orAll(repos []string) string {
	if len(repos) == 0 {
		return "all"
	}
	return strings.Join(repos, ",")
}

type targetOut struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	BaseURL      string `json:"base_url,omitempty"`
	APIURL       string `json:"api_url,omitempty"`
	Namespace    string `json:"namespace,omitempty"`
	URLTemplate  string `json:"url_template,omitempty"`
	Visibility   string `json:"visibility,omitempty"`
	AutoCreate   bool   `json:"auto_create"`
	MaxFileSize  int64  `json:"max_file_size,omitempty"`
	MaxLFSSize   int64  `json:"max_lfs_object_size,omitempty"`
	CredKind     string `json:"credential_kind"`
	CredUsername string `json:"credential_username,omitempty"`
	HasSecret    bool   `json:"has_secret"`
	AppID        string `json:"app_id,omitempty"`
	Installation string `json:"installation_id,omitempty"`
	// AppSlug is set for a GitHub App created from the console; with no
	// installation yet, the console offers to install it.
	AppSlug   string     `json:"app_slug,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// ExpiresAuto: the expiry was read from the platform.
	ExpiresAuto bool       `json:"expires_detected,omitempty"`
	CreatedAt   *time.Time `json:"created_at"`
	UpdatedAt   *time.Time `json:"updated_at"`
}

func toTargetOut(t *store.Target) targetOut {
	return targetOut{
		ID: t.ID, Name: t.Name, Provider: t.Provider, BaseURL: t.BaseURL, APIURL: t.APIURL,
		Namespace: t.Namespace, URLTemplate: t.URLTemplate, Visibility: t.Visibility, AutoCreate: t.AutoCreate,
		MaxFileSize: t.MaxFileSize, MaxLFSSize: t.MaxLFSObjectSize, CredKind: t.CredKind, CredUsername: t.CredUsername, HasSecret: len(t.CredSecret) > 0,
		AppID: t.AppID, Installation: t.InstallationID, AppSlug: t.AppSlug,
		ExpiresAt: ts(t.ExpiresAt), ExpiresAuto: t.ExpiresAuto, CreatedAt: ts(t.CreatedAt), UpdatedAt: ts(t.UpdatedAt),
	}
}

func (s *Server) applyTargetIn(t *store.Target, in *targetIn) error {
	set := func(dst *string, src *string) {
		if src != nil {
			*dst = strings.TrimSpace(*src)
		}
	}
	set(&t.Provider, in.Provider)
	set(&t.BaseURL, in.BaseURL)
	set(&t.APIURL, in.APIURL)
	set(&t.Namespace, in.Namespace)
	set(&t.URLTemplate, in.URLTemplate)
	set(&t.Visibility, in.Visibility)
	if in.AutoCreate != nil {
		t.AutoCreate = *in.AutoCreate
	}
	if in.MaxFileSize != nil {
		t.MaxFileSize = *in.MaxFileSize
	}
	if in.MaxLFSSize != nil {
		t.MaxLFSObjectSize = *in.MaxLFSSize
	}
	if in.ExpiresAt != nil {
		if *in.ExpiresAt == "" {
			t.ExpiresAt = 0
		} else {
			et, err := time.Parse(time.RFC3339, *in.ExpiresAt)
			if err != nil {
				if et, err = time.Parse("2006-01-02", *in.ExpiresAt); err != nil {
					return badRequest("expires_at must be RFC3339 or YYYY-MM-DD")
				}
			}
			t.ExpiresAt = store.FromTime(et)
		}
		// Set by hand; cleared means "read it from the platform".
		t.ExpiresAuto = false
	}
	if c := in.Credential; c != nil {
		kind := c.Kind
		if kind == "" {
			kind = "token"
		}
		switch kind {
		case "none", "token", "basic", "ssh":
			t.AppID, t.InstallationID = "", ""
		case provider.CredGitHubApp:
			if t.Provider != "github" {
				return badRequest("github-app credentials are for github targets")
			}
			if c.AppID != "" {
				if _, err := strconv.ParseInt(c.AppID, 10, 64); err != nil {
					return badRequest("app_id must be the App's numeric ID")
				}
				t.AppID = c.AppID
			}
			if c.InstallationID != "" {
				if _, err := strconv.ParseInt(c.InstallationID, 10, 64); err != nil {
					return badRequest("installation_id must be numeric")
				}
				t.InstallationID = c.InstallationID
			} else if c.AppID != "" || c.Secret != "" || t.CredKind != kind {
				t.InstallationID = "" // looked up again for the new App or key
			}
			if c.Secret != "" {
				if _, err := provider.ParseAppKey(c.Secret); err != nil {
					return badRequest("%v", err)
				}
			} else if t.CredKind != kind {
				return badRequest("a github-app credential needs the App's private key (secret)")
			}
		default:
			return badRequest("credential kind must be none, token, basic, ssh or github-app")
		}
		// An omitted username keeps the stored one (unless the kind changes).
		if c.Username != "" || kind != t.CredKind {
			t.CredUsername = c.Username
		}
		t.CredKind = kind
		if c.SSHKnownHosts != "" || kind != "ssh" {
			t.SSHKnownHosts = c.SSHKnownHosts
		}
		if kind == "none" {
			t.CredSecret = nil
		} else if c.Secret != "" {
			sealed, err := s.box.Seal([]byte(c.Secret), t.CredentialAAD())
			if err != nil {
				return err
			}
			t.CredSecret = sealed
			if in.ExpiresAt == nil {
				// The expiry belonged to the old secret.
				t.ExpiresAt, t.ExpiresAuto = 0, false
			}
		} else if len(t.CredSecret) == 0 {
			return badRequest("credential secret is required for kind %s", kind)
		}
	}
	switch t.Visibility {
	case "", "private", "public", "internal":
	default:
		return badRequest("visibility must be private, public or internal")
	}
	for field, v := range map[string]string{"base_url": t.BaseURL, "api_url": t.APIURL} {
		if v == "" {
			continue
		}
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.User != nil {
			return badRequest("%s must be an http(s) URL without credentials or query, e.g. https://git.example.com", field)
		}
		if _, err := strconv.Atoi(u.Port()); u.Port() != "" && err != nil {
			return badRequest("%s has an invalid port", field)
		}
	}
	p, err := provider.Get(t.Provider)
	if err != nil {
		return badRequest("%v", err)
	}
	if err := p.Validate(t); err != nil {
		return badRequest("%v", err)
	}
	return nil
}

func (s *Server) apiListTargets(w http.ResponseWriter, r *http.Request) {
	ts, err := s.store.ListTargets(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	out := []targetOut{}
	for _, t := range ts {
		out = append(out, toTargetOut(t))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiCreateTarget(w http.ResponseWriter, r *http.Request) {
	var in targetIn
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.Name == nil || !validName(*in.Name) {
		s.fail(w, badRequest("name is required (letters, digits, '-', '_', '.')"))
		return
	}
	t := &store.Target{Name: *in.Name, CredKind: "none", AutoCreate: true}
	if err := s.applyTargetIn(t, &in); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.fillLoginUsername(r.Context(), t, &in); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.fillAppInstallation(r.Context(), t, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.Credential != nil {
		s.detectExpiry(r.Context(), t, in.Credential.Secret)
	}
	if err := s.store.CreateTarget(r.Context(), t); err != nil {
		s.fail(w, err)
		return
	}
	noteAudit(r, "target %s (%s, credential %s)", t.Name, t.Provider, t.CredKind)
	writeJSON(w, http.StatusCreated, toTargetOut(t))
}

func validName(n string) bool {
	if n == "" || len(n) > 64 {
		return false
	}
	for _, c := range n {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

func (s *Server) apiGetTarget(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTargetByName(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toTargetOut(t))
}

func (s *Server) apiUpdateTarget(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTargetByName(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	var in targetIn
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.Name != nil && *in.Name != t.Name {
		s.fail(w, badRequest("targets cannot be renamed"))
		return
	}
	old := *t
	if err := s.applyTargetIn(t, &in); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.fillLoginUsername(r.Context(), t, &in); err != nil {
		s.fail(w, err)
		return
	}
	if err := s.fillAppInstallation(r.Context(), t, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.Credential != nil && in.Credential.Secret != "" {
		s.detectExpiry(r.Context(), t, in.Credential.Secret)
	} else if in.ExpiresAt != nil && *in.ExpiresAt == "" {
		if secret, err := s.targetSecret(r.Context(), t); err == nil {
			s.detectExpiry(r.Context(), t, secret)
		}
	}
	// Mirrors that now point elsewhere (namespace, URL template, server
	// changed) forget what was learnt about their old repositories, in the
	// same transaction that stores the change, while no sync of those
	// repositories runs. The update only applies if nobody changed the
	// target meanwhile (the waits above and below can be long).
	moved, release, err := s.leaseMovedRemotes(r.Context(), &old, t)
	if err != nil {
		s.fail(w, err)
		return
	}
	err = s.store.UpdateTargetChecked(r.Context(), t, old.UpdatedAt, flattenIDs(moved))
	release()
	if errors.Is(err, store.ErrConflict) {
		err = &apiError{status: http.StatusConflict, err: errors.New("the target was changed by someone else meanwhile; nothing was changed, reload it and try again")}
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	for repoID, ids := range moved {
		s.mgr.Enqueue(repoID, syncer.Request{Trigger: syncer.TriggerManual, RemoteIDs: ids})
	}
	if n := countIDs(moved); n > 0 {
		noteAudit(r, "changed %s; %d mirror(s) now point at another location", strings.Join(in.fields(), ", "), n)
	} else {
		noteAudit(r, "changed %s", strings.Join(in.fields(), ", "))
	}
	writeJSON(w, http.StatusOK, toTargetOut(t))
}

// remoteLocation is where a remote points: its explicit URL, or the one its
// target's provider derives.
func remoteLocation(t *store.Target, rem *store.Remote) string {
	if rem.URL != "" {
		return rem.URL
	}
	p, err := provider.Get(t.Provider)
	if err != nil {
		return ""
	}
	u, _ := p.RepoURL(t, rem.Namespace, rem.Name)
	return u
}

// movedRemotes groups by repository the target's remotes whose location
// differs between old and updated.
func (s *Server) movedRemotes(ctx context.Context, old, updated *store.Target) (map[int64][]int64, error) {
	remotes, err := s.store.ListRemotesByTarget(ctx, old.ID)
	if err != nil {
		return nil, err
	}
	moved := map[int64][]int64{}
	for _, rem := range remotes {
		if remoteLocation(updated, rem) != remoteLocation(old, rem) {
			moved[rem.RepoID] = append(moved[rem.RepoID], rem.ID)
		}
	}
	return moved, nil
}

// leaseMovedRemotes takes the sync leases of every repository with a remote
// that the target change moves, and returns those remotes (as of when all
// the leases are held: a remote added while waiting is included). release
// must be called once the change is stored.
func (s *Server) leaseMovedRemotes(ctx context.Context, old, updated *store.Target) (map[int64][]int64, func(), error) {
	var releases []func()
	release := func() {
		for _, r := range releases {
			r()
		}
	}
	held := map[int64]bool{}
	for attempt := 0; attempt < 5; attempt++ {
		moved, err := s.movedRemotes(ctx, old, updated)
		if err != nil {
			release()
			return nil, nil, err
		}
		var need []int64
		for repoID := range moved {
			if !held[repoID] {
				need = append(need, repoID)
			}
		}
		if len(need) == 0 {
			return moved, release, nil
		}
		r, err := s.mgr.HoldLeases(ctx, need, "relocate")
		if err != nil {
			release()
			return nil, nil, &apiError{status: http.StatusConflict, err: fmt.Errorf("the target was not changed: %w", err)}
		}
		releases = append(releases, r)
		for _, id := range need {
			held[id] = true
		}
	}
	release()
	return nil, nil, &apiError{status: http.StatusConflict, err: errors.New("the target was not changed: its mirrors keep changing; try again")}
}

func flattenIDs(m map[int64][]int64) []int64 {
	var out []int64
	for _, ids := range m {
		out = append(out, ids...)
	}
	return out
}

func countIDs(m map[int64][]int64) int {
	n := 0
	for _, ids := range m {
		n += len(ids)
	}
	return n
}

func (s *Server) apiDeleteTarget(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTargetByName(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.store.DeleteTarget(r.Context(), t.ID); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			err = &apiError{status: http.StatusConflict, err: err}
		}
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiCheckTarget(w http.ResponseWriter, r *http.Request) {
	t, err := s.store.GetTargetByName(r.Context(), r.PathValue("name"))
	if err != nil {
		s.fail(w, err)
		return
	}
	p, err := provider.Get(t.Provider)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in struct {
		// Write also runs the write check in a scratch repository.
		Write bool `json:"write"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	timeout := 30 * time.Second
	if in.Write {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	s.findAppInstallation(ctx, t) // a GitHub App installed later from GitHub's pages
	secret, err := s.targetSecret(ctx, t)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	who, err := p.Check(ctx, t, secret)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	out := map[string]any{"ok": true, "identity": who}
	before := t.ExpiresAt
	s.detectExpiry(ctx, t, secret)
	if t.ExpiresAt != before {
		if err := s.store.SetDetectedExpiry(ctx, t.ID, t.ExpiresAt); err != nil {
			s.log.Warn("store credential expiry", "target", t.Name, "err", err)
		}
	}
	if t.ExpiresAt != 0 {
		out["expires_at"] = ts(t.ExpiresAt)
		out["expires_detected"] = t.ExpiresAuto
	}
	if in.Write {
		wr := s.writeCheck(ctx, t, secret)
		out["ok"], out["steps"] = wr.ok(), wr.Steps
		var failed []string
		for _, st := range wr.Steps {
			if st.State == "failed" {
				failed = append(failed, st.Name)
			}
		}
		note := "write check passed"
		if len(failed) > 0 {
			note = "write check failed: " + strings.Join(failed, ", ")
		}
		if wr.Leftover != "" {
			out["leftover"] = wr.Leftover
			note += "; scratch repository " + wr.Leftover + " left on the platform"
		}
		noteAudit(r, "%s", note)
	}
	writeJSON(w, http.StatusOK, out)
}

// detectExpiry reads the credential's expiry from the platform (see
// provider.ExpiryReporter) into t, unless an administrator set one. secret
// is the plain credential. When the platform cannot tell, t is unchanged.
func (s *Server) detectExpiry(ctx context.Context, t *store.Target, secret string) {
	if (t.ExpiresAt != 0 && !t.ExpiresAuto) || (t.CredKind != "token" && t.CredKind != "basic") || secret == "" {
		return
	}
	p, err := provider.Get(t.Provider)
	if err != nil {
		return
	}
	er, ok := p.(provider.ExpiryReporter)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	exp, known, err := er.TokenExpiry(ctx, t, secret)
	if err != nil {
		s.log.Debug("read credential expiry", "target", t.Name, "err", err)
		return
	}
	if !known {
		return
	}
	var at int64
	if !exp.IsZero() {
		at = store.FromTime(exp)
	}
	t.ExpiresAt, t.ExpiresAuto = at, at != 0
}

// refreshDetectedExpiry reads detected expiries again once a day (a token
// may have been extended or regenerated on the platform), and for targets
// stored before detection existed.
func (s *Server) refreshDetectedExpiry(ctx context.Context) {
	targets, err := s.store.ListTargets(ctx)
	if err != nil {
		return
	}
	for _, t := range targets {
		if (t.ExpiresAt != 0 && !t.ExpiresAuto) || (t.CredKind != "token" && t.CredKind != "basic") {
			continue
		}
		s.expiryMu.Lock()
		last, ok := s.expiryRead[t.ID]
		s.expiryMu.Unlock()
		if ok && time.Since(last) < 24*time.Hour {
			continue
		}
		secret, err := s.targetSecret(ctx, t)
		if err != nil {
			continue
		}
		before := t.ExpiresAt
		s.detectExpiry(ctx, t, secret)
		s.expiryMu.Lock()
		s.expiryRead[t.ID] = time.Now()
		s.expiryMu.Unlock()
		if t.ExpiresAt != before {
			if err := s.store.SetDetectedExpiry(ctx, t.ID, t.ExpiresAt); err != nil {
				s.log.Warn("store credential expiry", "target", t.Name, "err", err)
			}
		}
	}
}

// fillLoginUsername asks the platform for the token owner's login when the
// provider needs it as the Git username and none was given.
func (s *Server) fillLoginUsername(ctx context.Context, t *store.Target, in *targetIn) error {
	p, err := provider.Get(t.Provider)
	if err != nil {
		return err
	}
	lu, ok := p.(provider.LoginUsername)
	if !ok || !lu.UsesLoginUsername() || in.Credential == nil || in.Credential.Secret == "" || in.Credential.Username != "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	login, err := p.Check(ctx, t, in.Credential.Secret)
	if err != nil {
		return badRequest("cannot look up the token owner's login (pass --username): %v", err)
	}
	t.CredUsername = login
	return nil
}

// fillAppInstallation looks up a GitHub App's installation on the target's
// namespace when none was given. It also proves that the App ID and key
// work before the target is stored.
func (s *Server) fillAppInstallation(ctx context.Context, t *store.Target, in *targetIn) error {
	if t.CredKind != provider.CredGitHubApp {
		return nil
	}
	key := ""
	if in.Credential != nil && in.Credential.Secret != "" {
		key = in.Credential.Secret
	} else if len(t.CredSecret) > 0 {
		b, err := s.box.Open(t.CredSecret, t.CredentialAAD())
		if err != nil {
			return err
		}
		key = string(b)
	}
	if t.AppID == "" || key == "" {
		return badRequest("a github-app credential needs app_id and the App's private key")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if t.InstallationID == "" {
		id, err := provider.FindAppInstallation(ctx, t, key)
		if err != nil {
			return badRequest("%v", err)
		}
		t.InstallationID = id
	}
	if _, err := provider.ResolveSecret(ctx, t, key); err != nil {
		return badRequest("%v", err)
	}
	return nil
}

// targetSecret is the secret for API calls and git (for GitHub Apps a
// fresh installation token).
func (s *Server) targetSecret(ctx context.Context, t *store.Target) (string, error) {
	if len(t.CredSecret) == 0 {
		return "", nil
	}
	b, err := s.box.Open(t.CredSecret, t.CredentialAAD())
	if err != nil {
		return "", err
	}
	return provider.ResolveSecret(ctx, t, string(b))
}

// ----------------------------------------------------------------- bindings

type bindingOut struct {
	ID           int64  `json:"id"`
	Org          string `json:"org"`
	Target       string `json:"target"`
	Namespace    string `json:"namespace,omitempty"`
	OnDivergence string `json:"on_divergence"`
	NameTemplate string `json:"name_template"`
}

func (s *Server) apiListBindings(w http.ResponseWriter, r *http.Request) {
	bs, err := s.store.ListBindings(r.Context(), "")
	if err != nil {
		s.fail(w, err)
		return
	}
	out := []bindingOut{}
	for _, b := range bs {
		out = append(out, bindingOut{ID: b.ID, Org: b.Org, Target: b.TargetName, Namespace: b.Namespace, OnDivergence: b.OnDivergence, NameTemplate: b.NameTemplate})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiCreateBinding(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Org           string `json:"org"`
		Target        string `json:"target"`
		Namespace     string `json:"namespace"`
		OnDivergence  string `json:"on_divergence"`
		NameTemplate  string `json:"name_template"`
		ApplyExisting bool   `json:"apply_existing"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.Org == "" || in.Target == "" {
		s.fail(w, badRequest("org and target are required"))
		return
	}
	if in.Org != "*" && !validName(in.Org) {
		s.fail(w, badRequest("invalid org %q", in.Org))
		return
	}
	if in.OnDivergence == "" {
		in.OnDivergence = store.OnDivergenceAlert
	}
	if in.OnDivergence != store.OnDivergenceAlert && in.OnDivergence != store.OnDivergenceOverwrite {
		s.fail(w, badRequest("on_divergence must be alert or overwrite"))
		return
	}
	if in.NameTemplate == "" {
		in.NameTemplate = "{name}"
	}
	if !strings.Contains(in.NameTemplate, "{name}") || strings.ContainsAny(strings.NewReplacer("{org}", "", "{name}", "").Replace(in.NameTemplate), "/{} ") {
		s.fail(w, badRequest("name_template must contain {name} and may add {org} and literal text, e.g. {org}-{name}"))
		return
	}
	t, err := s.store.GetTargetByName(r.Context(), in.Target)
	if err != nil {
		s.fail(w, badRequest("target %q not found", in.Target))
		return
	}
	b := &store.Binding{Org: in.Org, TargetID: t.ID, TargetName: t.Name, Namespace: in.Namespace, OnDivergence: in.OnDivergence, NameTemplate: in.NameTemplate}
	if err := s.store.CreateBinding(r.Context(), b); err != nil {
		s.fail(w, err)
		return
	}
	noteAudit(r, "binding %s → %s (name %s, on divergence %s)", b.Org, t.Name, b.NameTemplate, b.OnDivergence)
	applied := 0
	skipped := []string{}
	if in.ApplyExisting {
		repos, err := s.store.ListRepos(r.Context())
		if err != nil {
			s.fail(w, err)
			return
		}
		for _, repo := range repos {
			org, _, _ := strings.Cut(repo.Slug, "/")
			if in.Org != "*" && in.Org != org {
				continue
			}
			// A non-empty pre-existing mirror still has to be adopted.
			rem, err := s.reg.ApplyBinding(r.Context(), repo, b)
			switch {
			case err == nil:
				applied++
				s.mgr.Enqueue(repo.ID, syncer.Request{Trigger: syncer.TriggerManual, RemoteIDs: []int64{rem.ID}})
			case errors.Is(err, registry.ErrLocationTaken):
				skipped = append(skipped, repo.Slug+": "+err.Error())
			case errors.Is(err, store.ErrConflict):
				// already mirrored to this target
			default:
				s.fail(w, err)
				return
			}
		}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"binding":          bindingOut{ID: b.ID, Org: b.Org, Target: t.Name, Namespace: b.Namespace, OnDivergence: b.OnDivergence, NameTemplate: b.NameTemplate},
		"applied_to_repos": applied,
		"skipped":          skipped,
	})
}

func (s *Server) apiDeleteBinding(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.fail(w, badRequest("invalid id"))
		return
	}
	if bs, err := s.store.ListBindings(r.Context(), ""); err == nil {
		for _, b := range bs {
			if b.ID == id {
				noteAudit(r, "binding %s → %s", b.Org, b.TargetName)
			}
		}
	}
	if err := s.store.DeleteBinding(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// -------------------------------------------------------------------- repos

type divOut struct {
	Ref         string     `json:"ref"`
	HubSHA      string     `json:"hub_sha,omitempty"`
	RemoteSHA   string     `json:"remote_sha,omitempty"`
	ExpectedSHA string     `json:"expected_sha,omitempty"`
	Reason      string     `json:"reason"`
	DetectedAt  *time.Time `json:"detected_at"`
}

type remoteOut struct {
	ID                  int64      `json:"id"`
	Label               string     `json:"label"`
	Target              string     `json:"target"`
	Provider            string     `json:"provider"`
	Namespace           string     `json:"namespace,omitempty"`
	Name                string     `json:"name"`
	URL                 string     `json:"url"`
	OnDivergence        string     `json:"on_divergence"`
	Enabled             bool       `json:"enabled"`
	Adopt               bool       `json:"adopt"`
	NeedsAdoption       bool       `json:"needs_adoption,omitempty"`
	State               string     `json:"state"`
	LastError           string     `json:"last_error,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures,omitempty"`
	LastSyncAt          *time.Time `json:"last_sync_at,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	NextRetryAt         *time.Time `json:"next_retry_at,omitempty"`
	Divergences         []divOut   `json:"divergences,omitempty"`
	// The mirror's view: ref maps and subdirectory, and a summary.
	Refs   []string `json:"refs,omitempty"`
	Subdir string   `json:"subdir,omitempty"`
	View   string   `json:"view,omitempty"`
}

type repoOut struct {
	ID            int64       `json:"id"`
	Slug          string      `json:"slug"`
	CloneURL      string      `json:"clone_url"`
	SSHURL        string      `json:"ssh_url,omitempty"`
	DefaultBranch string      `json:"default_branch,omitempty"`
	Visibility    string      `json:"visibility"`
	State         string      `json:"state"`
	Busy          bool        `json:"busy"`
	CreatedAt     *time.Time  `json:"created_at"`
	Remotes       []remoteOut `json:"remotes"`
	// Protected lists the protection rules that apply (single repository
	// view only).
	Protected []protectionOut `json:"protected,omitempty"`
	// PushRules names the push rule sets that apply (single repository view).
	PushRules []string `json:"push_rules,omitempty"`
}

// stateRank orders remote states from best to worst for repo aggregation.
var stateRank = map[string]int{
	store.StateSynced: 0, store.StatePaused: 1, store.StatePending: 2, store.StateSyncing: 3,
	store.StateBehind: 4, store.StateDiverged: 5, store.StateFailed: 6,
}

func (s *Server) repoOut(ctx context.Context, repo *store.Repo, withDivergences bool) (repoOut, error) {
	out := repoOut{
		ID: repo.ID, Slug: repo.Slug, CloneURL: s.cfg.PublicURL + "/" + repo.Slug + ".git", SSHURL: s.SSHCloneURL(repo.Slug),
		DefaultBranch: repo.DefaultBranch, Visibility: repo.Visibility, CreatedAt: ts(repo.CreatedAt),
		Busy: s.mgr.Busy(repo.ID), Remotes: []remoteOut{},
	}
	remotes, err := s.store.ListRemotes(ctx, repo.ID)
	if err != nil {
		return out, err
	}
	out.State = "no-remotes"
	worst := -1
	targets := map[int64]*store.Target{}
	for _, rem := range remotes {
		t := targets[rem.TargetID]
		if t == nil {
			if t, err = s.store.GetTarget(ctx, rem.TargetID); err != nil {
				return out, err
			}
			targets[rem.TargetID] = t
		}
		url := rem.URL
		if url == "" {
			if p, err := provider.Get(t.Provider); err == nil {
				url, _ = p.RepoURL(t, rem.Namespace, rem.Name)
			}
		}
		ro := remoteOut{
			ID: rem.ID, Label: rem.Label(), Target: rem.TargetName, Provider: rem.Provider, Namespace: rem.EffectiveNamespace(),
			Name: rem.Name, URL: url, OnDivergence: rem.OnDivergence, Enabled: rem.Enabled, State: rem.State,
			Adopt: rem.Adopt, NeedsAdoption: !rem.Adopt && strings.HasPrefix(rem.LastError, syncer.ErrNeedsAdoption.Error()),
			LastError: rem.LastError, ConsecutiveFailures: rem.ConsecutiveFailures,
			LastSyncAt: ts(rem.LastSyncAt), LastSuccessAt: ts(rem.LastSuccessAt), NextRetryAt: ts(rem.NextRetryAt),
			Refs: rem.RefMap, Subdir: rem.Subdir,
		}
		if v, err := syncer.ViewOf(rem); err == nil {
			ro.View = v.Describe()
		}
		if withDivergences {
			divs, err := s.store.ListDivergences(ctx, rem.ID)
			if err != nil {
				return out, err
			}
			for _, d := range divs {
				ro.Divergences = append(ro.Divergences, divOut{Ref: d.Ref, HubSHA: d.HubSHA, RemoteSHA: d.RemoteSHA,
					ExpectedSHA: d.ExpectedSHA, Reason: d.Reason, DetectedAt: ts(d.DetectedAt)})
			}
		}
		if r := stateRank[rem.State]; r > worst {
			worst = r
			out.State = rem.State
		}
		out.Remotes = append(out.Remotes, ro)
	}
	return out, nil
}

func (s *Server) repoFromPath(r *http.Request) (*store.Repo, error) {
	slug := r.PathValue("org") + "/" + strings.TrimSuffix(r.PathValue("name"), ".git")
	repo, err := s.store.GetRepoBySlug(r.Context(), slug)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &apiError{status: http.StatusNotFound, err: fmt.Errorf("repository %s not found", slug)}
	}
	return repo, err
}

func (s *Server) apiListRepos(w http.ResponseWriter, r *http.Request) {
	repos, err := s.store.ListRepos(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	out := []repoOut{}
	for _, repo := range repos {
		ro, err := s.repoOut(r.Context(), repo, false)
		if err != nil {
			s.fail(w, err)
			return
		}
		out = append(out, ro)
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiCreateRepo(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Slug       string   `json:"slug"`
		Visibility string   `json:"visibility"`
		Bindings   *bool    `json:"bindings"`
		Targets    []string `json:"targets"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	useBindings := in.Bindings == nil || *in.Bindings
	noteAuditRepo(r, in.Slug)
	repo, created, err := s.reg.CreateRepo(r.Context(), in.Slug, in.Visibility, useBindings)
	if err != nil {
		if !errors.Is(err, store.ErrConflict) {
			err = badRequest("%v", err)
		}
		s.fail(w, err)
		return
	}
	if !created {
		s.fail(w, &apiError{status: http.StatusConflict, err: fmt.Errorf("repository %s already exists", repo.Slug)})
		return
	}
	noteAuditRepo(r, repo.Slug)
	noteAudit(r, "visibility %s", repo.Visibility)
	for _, t := range in.Targets {
		if _, err := s.reg.AddRemote(r.Context(), repo, t, "", "", "", "", false); err != nil {
			s.fail(w, badRequest("add remote %s: %v", t, err))
			return
		}
	}
	ro, err := s.repoOut(r.Context(), repo, false)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, ro)
}

func (s *Server) apiGetRepo(w http.ResponseWriter, r *http.Request) {
	repo, err := s.repoFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	ro, err := s.repoOut(r.Context(), repo, true)
	if err != nil {
		s.fail(w, err)
		return
	}
	ro.Protected = s.protectionsFor(r, repo.Slug)
	ro.PushRules = s.pushRulesFor(r, repo.Slug)
	writeJSON(w, http.StatusOK, ro)
}

func (s *Server) apiDeleteRepo(w http.ResponseWriter, r *http.Request) {
	repo, err := s.repoFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if s.mgr.Busy(repo.ID) {
		s.fail(w, &apiError{status: http.StatusConflict, err: errors.New("a sync is running; try again shortly")})
		return
	}
	trash, err := s.reg.DeleteRepo(r.Context(), repo)
	if err != nil {
		s.fail(w, err)
		return
	}
	if s.bundles != nil {
		s.bundles.Remove(repo.Slug)
	}
	noteAudit(r, "moved to %s", trash)
	writeJSON(w, http.StatusOK, map[string]string{"moved_to": trash})
}

func (s *Server) apiAddRemote(w http.ResponseWriter, r *http.Request) {
	repo, err := s.repoFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in struct {
		Target       string `json:"target"`
		Namespace    string `json:"namespace"`
		Name         string `json:"name"`
		URL          string `json:"url"`
		OnDivergence string `json:"on_divergence"`
		Adopt        bool   `json:"adopt"`
		// Refs and Subdir are the mirror's view (see syncer.View).
		Refs   []string `json:"refs"`
		Subdir string   `json:"subdir"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	view, err := syncer.ParseView(in.Refs, in.Subdir)
	if err != nil {
		s.fail(w, badRequest("%v", err))
		return
	}
	rem, err := s.reg.AddRemoteView(r.Context(), repo, in.Target, in.Namespace, in.Name, in.URL, in.OnDivergence, in.Adopt, viewRefs(view), view.Subdir)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, registry.ErrLocationTaken) {
			status = http.StatusConflict
		}
		s.fail(w, &apiError{status: status, err: err})
		return
	}
	s.mgr.Enqueue(repo.ID, syncer.Request{Trigger: syncer.TriggerManual, RemoteIDs: []int64{rem.ID}})
	if d := view.Describe(); d != "" {
		noteAudit(r, "mirror %s (on divergence %s, adopt %t; view: %s)", rem.Label(), rem.OnDivergence, rem.Adopt, d)
	} else {
		noteAudit(r, "mirror %s (on divergence %s, adopt %t)", rem.Label(), rem.OnDivergence, rem.Adopt)
	}
	ro, err := s.repoOut(r.Context(), repo, false)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, ro)
}

// viewRefs is how a view's ref maps are stored (normalized "SRC:DST").
func viewRefs(v syncer.View) []string {
	var out []string
	for _, m := range v.Maps {
		out = append(out, m.String())
	}
	return out
}

func (s *Server) remoteFromPath(r *http.Request, repo *store.Repo) (*store.Remote, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, badRequest("invalid remote id")
	}
	rem, err := s.store.GetRemote(r.Context(), id)
	if err != nil || rem.RepoID != repo.ID {
		return nil, &apiError{status: http.StatusNotFound, err: errors.New("remote not found")}
	}
	return rem, nil
}

func (s *Server) apiUpdateRemote(w http.ResponseWriter, r *http.Request) {
	repo, err := s.repoFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in struct {
		Enabled      *bool     `json:"enabled"`
		OnDivergence *string   `json:"on_divergence"`
		URL          *string   `json:"url"`
		Adopt        *bool     `json:"adopt"`
		Refs         *[]string `json:"refs"`
		Subdir       *string   `json:"subdir"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if in.OnDivergence != nil && *in.OnDivergence != store.OnDivergenceAlert && *in.OnDivergence != store.OnDivergenceOverwrite {
		s.fail(w, badRequest("on_divergence must be alert or overwrite"))
		return
	}
	release := func() {}
	if in.URL != nil {
		// The remote may move: no sync of the repository may run (and learn
		// about the old location) between reading it and storing the move.
		if release, err = s.mgr.HoldLeases(r.Context(), []int64{repo.ID}, "relocate"); err != nil {
			s.fail(w, &apiError{status: http.StatusConflict, err: err})
			return
		}
		defer release() // releasing twice is harmless
	}
	rem, err := s.remoteFromPath(r, repo)
	if err != nil {
		s.fail(w, err)
		return
	}
	t, err := s.store.GetTarget(r.Context(), rem.TargetID)
	if err != nil {
		s.fail(w, err)
		return
	}
	before := remoteLocation(t, rem)
	if in.Enabled != nil {
		rem.Enabled = *in.Enabled
	}
	if in.OnDivergence != nil {
		rem.OnDivergence = *in.OnDivergence
	}
	if in.URL != nil {
		rem.URL = strings.TrimSpace(*in.URL)
		if err := s.reg.LocationConflict(r.Context(), repo.ID, rem.TargetID, rem.Namespace, rem.Name, rem.URL); err != nil {
			s.fail(w, &apiError{status: http.StatusConflict, err: err})
			return
		}
	}
	if in.Adopt != nil {
		rem.Adopt = *in.Adopt
	}
	viewNote := ""
	if in.Refs != nil || in.Subdir != nil {
		refs, sub := rem.RefMap, rem.Subdir
		if in.Refs != nil {
			refs = *in.Refs
		}
		if in.Subdir != nil {
			sub = *in.Subdir
		}
		view, err := syncer.ParseView(refs, sub)
		if err != nil {
			s.fail(w, badRequest("%v", err))
			return
		}
		rem.RefMap, rem.Subdir = viewRefs(view), view.Subdir
		viewNote = "; view: everything"
		if d := view.Describe(); d != "" {
			viewNote = "; view: " + d
		}
	}
	moved := remoteLocation(t, rem) != before
	if moved {
		// Another repository: nothing learnt about the old one applies,
		// and it must be adopted (again) if it already has content.
		if in.Adopt == nil {
			rem.Adopt = false
		}
		err = s.store.RelocateRemote(r.Context(), rem)
	} else {
		err = s.store.UpdateRemoteConfig(r.Context(), rem)
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	where := ""
	if moved {
		where = "; moved to another location (what was known about the old one is forgotten)"
	}
	noteAudit(r, "mirror %s: enabled %t, on divergence %s, adopt %t%s%s", rem.Label(), rem.Enabled, rem.OnDivergence, rem.Adopt, viewNote, where)
	release() // the sync needs the lease
	s.mgr.Enqueue(repo.ID, syncer.Request{Trigger: syncer.TriggerManual, RemoteIDs: []int64{rem.ID}})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiDeleteRemote(w http.ResponseWriter, r *http.Request) {
	repo, err := s.repoFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	rem, err := s.remoteFromPath(r, repo)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.store.DeleteRemote(r.Context(), rem.ID); err != nil {
		s.fail(w, err)
		return
	}
	if rem.Subdir != "" {
		if err := s.mgr.ForgetSplits(r.Context(), s.reg.Path(repo.Slug), rem.ID); err != nil {
			s.log.Warn("remove directory split", "repo", repo.Slug, "mirror", rem.Label(), "err", err)
		}
	}
	noteAudit(r, "mirror %s", rem.Label())
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiSync(w http.ResponseWriter, r *http.Request) {
	repo, err := s.repoFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in struct {
		Overwrite bool    `json:"overwrite"`
		Wait      bool    `json:"wait"`
		RemoteIDs []int64 `json:"remote_ids"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	events := s.mgr.Enqueue(repo.ID, syncer.Request{Trigger: syncer.TriggerManual, Overwrite: in.Overwrite, RemoteIDs: in.RemoteIDs})
	if !in.Wait {
		writeJSON(w, http.StatusAccepted, map[string]any{"queued": true})
		return
	}
	timeout := time.NewTimer(s.cfg.Sync.PushTimeout.D() + time.Minute)
	defer timeout.Stop()
	var got []syncer.Event
	for {
		select {
		case e, ok := <-events:
			if !ok {
				writeJSON(w, http.StatusOK, map[string]any{"events": got})
				return
			}
			got = append(got, e)
		case <-timeout.C:
			writeJSON(w, http.StatusOK, map[string]any{"events": got, "timeout": true})
			return
		case <-r.Context().Done():
			return
		}
	}
}

type runOut struct {
	ID          int64      `json:"id"`
	Remote      string     `json:"remote"`
	Trigger     string     `json:"trigger"`
	Status      string     `json:"status"`
	RefsChanged int        `json:"refs_changed"`
	Error       string     `json:"error,omitempty"`
	Detail      string     `json:"detail,omitempty"`
	StartedAt   *time.Time `json:"started_at"`
	FinishedAt  *time.Time `json:"finished_at,omitempty"`
}

func (s *Server) apiRuns(w http.ResponseWriter, r *http.Request) {
	repo, err := s.repoFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	runs, err := s.store.ListRuns(r.Context(), repo.ID, limit)
	if err != nil {
		s.fail(w, err)
		return
	}
	out := []runOut{}
	for _, run := range runs {
		out = append(out, runOut{ID: run.ID, Remote: run.RemoteLabel, Trigger: run.Trigger, Status: run.Status,
			RefsChanged: run.RefsChanged, Error: run.Error, Detail: run.Detail, StartedAt: ts(run.StartedAt), FinishedAt: ts(run.FinishedAt)})
	}
	writeJSON(w, http.StatusOK, out)
}

// ------------------------------------------------------------------- tokens

type tokenOut struct {
	ID         int64      `json:"id"`
	Name       string     `json:"name"`
	Scopes     []string   `json:"scopes"`
	Repos      []string   `json:"repos,omitempty"`
	Token      string     `json:"token,omitempty"`
	CreatedAt  *time.Time `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
	RotatedAt  *time.Time `json:"rotated_at,omitempty"`
	// The value before the last rotation, while it still works.
	PreviousValidUntil *time.Time `json:"previous_valid_until,omitempty"`
	PreviousLastUsedAt *time.Time `json:"previous_last_used_at,omitempty"`
}

func toTokenOut(t *store.Token) tokenOut {
	out := tokenOut{ID: t.ID, Name: t.Name, Scopes: t.Scopes, Repos: t.Repos, CreatedAt: ts(t.CreatedAt), LastUsedAt: ts(t.LastUsedAt), RotatedAt: ts(t.RotatedAt)}
	if t.PrevActive() {
		out.PreviousValidUntil, out.PreviousLastUsedAt = ts(t.PrevExpiresAt), ts(t.PrevLastUsedAt)
	}
	return out
}

// maxTokenGrace bounds how long a rotated token's previous value works.
const maxTokenGrace = 30 * 24 * time.Hour

func (s *Server) tokenFromPath(r *http.Request) (*store.Token, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return nil, badRequest("invalid id")
	}
	t, err := s.store.GetToken(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, &apiError{status: http.StatusNotFound, err: errors.New("token not found")}
	}
	return t, err
}

// apiRotateToken gives a token a new value (shown once). Its name, scopes
// and repositories stay. grace ("24h", "7d"; default none) keeps the old
// value working meanwhile, so clients can switch over without an outage;
// after a leak, rotate without grace.
func (s *Server) apiRotateToken(w http.ResponseWriter, r *http.Request) {
	t, err := s.tokenFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	var in struct {
		Grace string `json:"grace"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	var grace time.Duration
	if in.Grace != "" && in.Grace != "0" {
		if grace, err = config.ParseDuration(in.Grace); err != nil || grace < 0 || grace > maxTokenGrace {
			s.fail(w, badRequest("grace must be a duration between 0 and 30d, e.g. 1h or 7d"))
			return
		}
	}
	plain, hash := auth.NewToken()
	var until int64
	if grace > 0 {
		until = store.FromTime(time.Now().Add(grace))
	}
	if err := s.store.RotateToken(r.Context(), t.ID, hash, until); err != nil {
		s.fail(w, err)
		return
	}
	t, err = s.store.GetToken(r.Context(), t.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	if grace > 0 {
		noteAudit(r, "token %s rotated; the previous value works until %s", t.Name, store.ToTime(until).UTC().Format(time.RFC3339))
	} else {
		noteAudit(r, "token %s rotated; the previous value stopped working", t.Name)
	}
	out := toTokenOut(t)
	out.Token = plain
	writeJSON(w, http.StatusOK, out)
}

// apiEndTokenGrace stops a rotated token's previous value now.
func (s *Server) apiEndTokenGrace(w http.ResponseWriter, r *http.Request) {
	t, err := s.tokenFromPath(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	if err := s.store.EndTokenGrace(r.Context(), t.ID); err != nil {
		s.fail(w, err)
		return
	}
	noteAudit(r, "token %s: the previous value stopped working", t.Name)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiListTokens(w http.ResponseWriter, r *http.Request) {
	toks, err := s.store.ListTokens(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	out := []tokenOut{}
	for _, t := range toks {
		out = append(out, toTokenOut(t))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) apiCreateToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name   string   `json:"name"`
		Scopes []string `json:"scopes"`
		Repos  []string `json:"repos"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	if !validName(in.Name) {
		s.fail(w, badRequest("name is required (letters, digits, '-', '_', '.')"))
		return
	}
	if strings.EqualFold(in.Name, auth.Admin().Name) {
		s.fail(w, badRequest("%q is reserved for the bootstrap admin token", in.Name))
		return
	}
	scopes, err := auth.ParseScopes(strings.Join(in.Scopes, ","))
	if err != nil {
		s.fail(w, badRequest("%v", err))
		return
	}
	repos, err := auth.ParseRepoPatterns(strings.Join(in.Repos, ","))
	if err != nil {
		s.fail(w, badRequest("%v", err))
		return
	}
	if slices.Contains(scopes, auth.ScopeEdge) && len(repos) > 0 {
		s.fail(w, badRequest("an edge token replicates every repository; create it without repository patterns"))
		return
	}
	plain, hash := auth.NewToken()
	t := &store.Token{Name: in.Name, Hash: hash, Scopes: scopes, Repos: repos}
	if err := s.store.CreateToken(r.Context(), t); err != nil {
		s.fail(w, err)
		return
	}
	noteAudit(r, "token %s (scopes %s; repos %s)", t.Name, strings.Join(t.Scopes, ","), orAll(t.Repos))
	writeJSON(w, http.StatusCreated, tokenOut{ID: t.ID, Name: t.Name, Scopes: t.Scopes, Repos: t.Repos, Token: plain, CreatedAt: ts(t.CreatedAt)})
}

func (s *Server) apiDeleteToken(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.fail(w, badRequest("invalid id"))
		return
	}
	if ts, err := s.store.ListTokens(r.Context()); err == nil {
		for _, t := range ts {
			if t.ID == id {
				noteAudit(r, "token %s", t.Name)
			}
		}
	}
	if err := s.store.DeleteToken(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
