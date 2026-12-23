package server

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/qwq-inc/gitrepo/internal/provider"
	"github.com/qwq-inc/gitrepo/internal/store"
)

// Creating a GitHub App in one go (GitHub's app manifest flow):
//
//  1. The console posts the settings (target name, organization, App name)
//     to /api/github-app/start and gets a URL to open. The response sets a
//     cookie that ties the flow to this browser.
//  2. That URL is a small page that posts the manifest to GitHub.
//  3. The person confirms on GitHub, which redirects to
//     /auth/github-app/created with a one-time code. Gitrepo exchanges it
//     for the App's ID and private key and stores them as a target.
//  4. The browser goes on to install the App; GitHub then redirects to
//     /auth/github-app/installed with the installation's ID, which
//     completes the target.
//
// The flow's state is sealed with the instance key (nothing is stored for a
// flow that is abandoned) and only accepted with the cookie from step 1, so
// a link crafted by someone else cannot plant their App in a target.

const (
	ghAppCookie  = "gitrepo_ghapp"
	ghAppFlowTTL = time.Hour
)

type ghAppState struct {
	Nonce  string `json:"n"`
	Step   string `json:"s"` // "create" | "install"
	Target string `json:"t"`
	Org    string `json:"o,omitempty"`
	Base   string `json:"b,omitempty"`
	Name   string `json:"m,omitempty"`
	Actor  string `json:"u"`
	Exp    int64  `json:"e"`
}

var (
	ghOrgRE     = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	ghAppNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,33}$`)
	ghInstallRE = regexp.MustCompile(`^[0-9]{1,20}$`)
)

func (s *Server) registerGitHubAppFlow(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/github-app/start", s.requireAdmin(s.apiGitHubAppStart))
	mux.HandleFunc("POST /api/github-app/install", s.requireAdmin(s.apiGitHubAppInstall))
	mux.HandleFunc("GET /auth/github-app/start", s.ghAppStartPage)
	mux.HandleFunc("GET /auth/github-app/created", s.ghAppCreated)
	mux.HandleFunc("GET /auth/github-app/installed", s.ghAppInstalled)
}

func (s *Server) sealGHState(st ghAppState) (string, error) {
	raw, _ := json.Marshal(st)
	sealed, err := s.box.Seal(raw, "github-app-flow")
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// openGHState checks the state against the browser's cookie.
func (s *Server) openGHState(r *http.Request, step string) (*ghAppState, error) {
	blob, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("state"))
	if err != nil || len(blob) == 0 {
		return nil, errors.New("the link is missing its state; start again from the console")
	}
	raw, err := s.box.Open(blob, "github-app-flow")
	if err != nil {
		return nil, errors.New("the link's state is invalid; start again from the console")
	}
	var st ghAppState
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, err
	}
	if st.Step != step {
		return nil, errors.New("this link belongs to another step; start again from the console")
	}
	if time.Now().Unix() > st.Exp {
		return nil, errors.New("the GitHub App setup expired; start again from the console")
	}
	ck, err := r.Cookie(ghAppCookie)
	if err != nil || subtle.ConstantTimeCompare([]byte(ck.Value), []byte(st.Nonce)) != 1 {
		return nil, errors.New("this GitHub App setup was started in another browser; start it again here")
	}
	return &st, nil
}

func (s *Server) setGHCookie(w http.ResponseWriter, nonce string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: ghAppCookie, Value: nonce, Path: "/auth/github-app/", MaxAge: maxAge,
		HttpOnly: true, Secure: strings.HasPrefix(s.cfg.PublicURL, "https://"), SameSite: http.SameSiteLaxMode,
	})
}

// ghTarget is the target the flow fills (not stored until the App exists).
func ghTarget(st *ghAppState) *store.Target {
	return &store.Target{Name: st.Target, Provider: "github", BaseURL: st.Base, Namespace: st.Org}
}

// ghAppDone sends the browser back to the console's targets page.
func ghAppDone(w http.ResponseWriter, r *http.Request, target string, err error) {
	q := url.Values{}
	if err != nil {
		q.Set("github_app_error", err.Error())
	} else {
		q.Set("github_app", target)
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, "/ui/#/targets?"+q.Encode(), http.StatusFound)
}

func (s *Server) apiGitHubAppStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Target  string `json:"target"`
		Org     string `json:"org"`
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	in.Target, in.Org, in.Name = strings.TrimSpace(in.Target), strings.TrimSpace(in.Org), strings.TrimSpace(in.Name)
	in.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	switch {
	case !validName(in.Target):
		s.fail(w, badRequest("the credential name is required (letters, digits, '-', '_', '.')"))
		return
	case in.Org != "" && !ghOrgRE.MatchString(in.Org):
		s.fail(w, badRequest("invalid organization %q", in.Org))
		return
	case !ghAppNameRE.MatchString(in.Name):
		s.fail(w, badRequest("the App name is required: up to 34 letters, digits, spaces, '.', '_' or '-' (unique on GitHub)"))
		return
	case in.BaseURL == "https://github.com":
		in.BaseURL = ""
	case in.BaseURL != "" && !strings.HasPrefix(in.BaseURL, "https://") && !strings.HasPrefix(in.BaseURL, "http://127.0.0.1") && !strings.HasPrefix(in.BaseURL, "http://localhost"):
		s.fail(w, badRequest("the GitHub address must be an https URL"))
		return
	}
	if _, err := s.store.GetTargetByName(r.Context(), in.Target); err == nil {
		s.fail(w, &apiError{status: http.StatusConflict, err: errors.New("a platform credential with this name exists")})
		return
	}
	if !strings.HasPrefix(s.cfg.PublicURL, "https://") && !strings.Contains(s.cfg.PublicURL, "://127.0.0.1") && !strings.Contains(s.cfg.PublicURL, "://localhost") {
		s.fail(w, badRequest("public_url (%s) must be the https address people reach Gitrepo at: GitHub sends the browser back there", s.cfg.PublicURL))
		return
	}
	nonce := randomHex(16)
	actor := "admin"
	if p, err := s.auth.FromRequest(r); err == nil && p != nil {
		actor = p.Name
	}
	state, err := s.sealGHState(ghAppState{Nonce: nonce, Step: "create", Target: in.Target, Org: in.Org, Base: in.BaseURL,
		Name: in.Name, Actor: actor, Exp: time.Now().Add(ghAppFlowTTL).Unix()})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.setGHCookie(w, nonce, int(ghAppFlowTTL/time.Second))
	where := "your account"
	if in.Org != "" {
		where = "organization " + in.Org
	}
	noteAudit(r, "GitHub App %q for target %s on %s: sent to GitHub", in.Name, in.Target, where)
	writeJSON(w, http.StatusOK, map[string]string{"url": "/auth/github-app/start?state=" + url.QueryEscape(state)})
}

// apiGitHubAppInstall returns a link that installs a target's App (created
// earlier from the console, not installed yet) and records the result.
func (s *Server) apiGitHubAppInstall(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Target string `json:"target"`
	}
	if err := decode(r, &in); err != nil {
		s.fail(w, err)
		return
	}
	t, err := s.store.GetTargetByName(r.Context(), in.Target)
	if err != nil {
		s.fail(w, err)
		return
	}
	if t.CredKind != provider.CredGitHubApp || t.AppSlug == "" {
		s.fail(w, badRequest("%s is not a GitHub App created from the console", t.Name))
		return
	}
	nonce := randomHex(16)
	actor := "admin"
	if p, err := s.auth.FromRequest(r); err == nil && p != nil {
		actor = p.Name
	}
	state, err := s.sealGHState(ghAppState{Nonce: nonce, Step: "install", Target: t.Name, Base: t.BaseURL, Actor: actor,
		Exp: time.Now().Add(ghAppFlowTTL).Unix()})
	if err != nil {
		s.fail(w, err)
		return
	}
	s.setGHCookie(w, nonce, int(ghAppFlowTTL/time.Second))
	writeJSON(w, http.StatusOK, map[string]string{"url": provider.AppInstallURL(t, t.AppSlug, state)})
}

var ghAppStartTmpl = template.Must(template.New("start").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Gitrepo · 创建 GitHub App</title><link rel="stylesheet" href="/ui/ui.css"><link rel="stylesheet" href="/ui/app.css">
<script src="/ui/theme.js"></script><script src="/ui/submit.js" defer></script></head>
<body class="logged-out"><div class="login"><div class="login-brand"><span class="brand-mark"><svg viewBox="0 0 24 24" width="17" height="17" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round"><circle cx="7" cy="5.5" r="2"/><circle cx="7" cy="18.5" r="2"/><circle cx="17" cy="9" r="2"/><path d="M7 7.5v9"/><path d="M17 11c0 3.5-3 4.5-8.2 6.2"/></svg></span>Gitrepo</div>
<form class="card login-card" id="manifest-form" method="post" action="{{.Action}}">
<h1>正在前往 GitHub</h1>
<p class="hint">在 GitHub 上确认创建 App「{{.Name}}」{{if .Org}}（组织 {{.Org}}）{{end}}。创建后会接着让你选择安装到哪些仓库，完成后自动回到 Gitrepo。</p>
<input type="hidden" name="manifest" value="{{.Manifest}}">
<button class="btn btn-primary" type="submit">继续前往 GitHub</button>
</form></div></body></html>`))

// ghAppStartPage posts the manifest to GitHub (a page of its own: the
// console's policy allows no form to leave the site).
func (s *Server) ghAppStartPage(w http.ResponseWriter, r *http.Request) {
	st, err := s.openGHState(r, "create")
	if err != nil {
		ghAppDone(w, r, "", err)
		return
	}
	t := ghTarget(st)
	manifest, _ := json.Marshal(provider.AppManifest(st.Name, s.cfg.PublicURL))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self' data:; form-action "+provider.WebOrigin(t)+"; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	ghAppStartTmpl.Execute(w, map[string]string{
		"Action": provider.AppManifestURL(t, st.Org, r.URL.Query().Get("state")), "Manifest": string(manifest),
		"Name": st.Name, "Org": st.Org,
	})
}

// ghAppCreated receives the new App, stores it as a target and goes on to
// install it.
func (s *Server) ghAppCreated(w http.ResponseWriter, r *http.Request) {
	st, err := s.openGHState(r, "create")
	if err != nil {
		ghAppDone(w, r, "", err)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		ghAppDone(w, r, "", errors.New("GitHub did not create the App"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	t := ghTarget(st)
	app, err := provider.ConvertAppManifest(ctx, t, code)
	if err != nil {
		s.auditGHApp(r, st, http.StatusBadGateway, "create App: "+err.Error())
		ghAppDone(w, r, "", err)
		return
	}
	t.CredKind, t.AppID, t.AppSlug, t.AutoCreate = provider.CredGitHubApp, app.ID.String(), app.Slug, true
	if t.Namespace == "" {
		t.Namespace = app.Owner.Login
	}
	// The App exists on GitHub now: never lose its key over a name taken
	// meanwhile.
	if _, err := s.store.GetTargetByName(ctx, t.Name); err == nil {
		t.Name = t.Name + "-" + app.ID.String()
	}
	if t.CredSecret, err = s.box.Seal([]byte(app.PEM), t.CredentialAAD()); err != nil {
		ghAppDone(w, r, "", err)
		return
	}
	if err := s.store.CreateTarget(ctx, t); err != nil {
		ghAppDone(w, r, "", err)
		return
	}
	s.auditGHApp(r, st, http.StatusCreated, "created GitHub App "+app.Slug+" ("+app.ID.String()+"), stored as target "+t.Name)
	next, err := s.sealGHState(ghAppState{Nonce: st.Nonce, Step: "install", Target: t.Name, Base: st.Base, Actor: st.Actor,
		Exp: time.Now().Add(ghAppFlowTTL).Unix()})
	if err != nil {
		ghAppDone(w, r, t.Name, nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, provider.AppInstallURL(t, app.Slug, next), http.StatusFound)
}

// ghAppInstalled records where the App was installed.
func (s *Server) ghAppInstalled(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("state") == "" {
		// Installed from GitHub's own pages: nothing ties it to a target
		// here; the target's check finds the installation.
		ghAppDone(w, r, "", errors.New("the App was installed on GitHub; open the platform credential and run its check to finish"))
		return
	}
	st, err := s.openGHState(r, "install")
	if err != nil {
		ghAppDone(w, r, "", err)
		return
	}
	id := q.Get("installation_id")
	if !ghInstallRE.MatchString(id) {
		ghAppDone(w, r, st.Target, errors.New("the App was not installed (no installation ID); install it from the platform credentials page"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	t, err := s.store.GetTargetByName(ctx, st.Target)
	if err != nil {
		ghAppDone(w, r, "", err)
		return
	}
	key, err := s.box.Open(t.CredSecret, t.CredentialAAD())
	if err != nil {
		ghAppDone(w, r, "", err)
		return
	}
	account, err := provider.AppInstallationAccount(ctx, t, string(key), id)
	if err != nil {
		s.auditGHApp(r, st, http.StatusBadGateway, "install App: "+err.Error())
		ghAppDone(w, r, "", err)
		return
	}
	if err := s.store.SetAppInstallation(ctx, t.ID, id, account); err != nil {
		ghAppDone(w, r, "", err)
		return
	}
	s.setGHCookie(w, "", -1)
	s.auditGHApp(r, st, http.StatusOK, "GitHub App of target "+t.Name+" installed on "+account+" (installation "+id+")")
	ghAppDone(w, r, t.Name, nil)
}

func (s *Server) auditGHApp(r *http.Request, st *ghAppState, status int, detail string) {
	s.recordAudit(&store.AuditEntry{Actor: st.Actor, Via: "api", ClientAddr: s.clientAddr(r), Action: "github app setup", Status: status, Detail: detail})
}

// findAppInstallation completes a GitHub App target whose installation is
// not known yet (installed later from GitHub's pages).
func (s *Server) findAppInstallation(ctx context.Context, t *store.Target) {
	if t.CredKind != provider.CredGitHubApp || t.InstallationID != "" || t.Namespace == "" {
		return
	}
	key, err := s.box.Open(t.CredSecret, t.CredentialAAD())
	if err != nil {
		return
	}
	id, err := provider.FindAppInstallation(ctx, t, string(key))
	if err != nil {
		return
	}
	if err := s.store.SetAppInstallation(ctx, t.ID, id, ""); err == nil {
		t.InstallationID = id
	}
}
