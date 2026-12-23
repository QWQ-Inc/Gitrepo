package server_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// The console creates a GitHub App in one go: the manifest goes to GitHub,
// GitHub returns a code for the App's ID and key, the App is installed, and
// the target is complete.
func TestGitHubAppFromManifest(t *testing.T) {
	e := newEnv(t)
	fake := newFakePlatforms(t)
	ghWeb := fake.srv.URL + "/gh"

	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	start := func(body map[string]any) (string, *http.Response) {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, e.cfg.PublicURL+"/api/github-app/start", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+adminToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			URL string `json:"url"`
		}
		json.NewDecoder(resp.Body).Decode(&out)
		return out.URL, resp
	}
	get := func(c *http.Client, u string) (*http.Response, string) {
		t.Helper()
		if strings.HasPrefix(u, "/") {
			u = e.cfg.PublicURL + u
		}
		resp, err := c.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}

	// Bad settings are refused before anything goes to GitHub.
	for _, bad := range []map[string]any{
		{"target": "github", "name": ""},
		{"target": "x y", "name": "gitrepo"},
		{"target": "github", "name": "gitrepo", "org": "-bad"},
		{"target": "github", "name": "this name is far too long for github apps"},
	} {
		if _, resp := start(bad); resp.StatusCode != 400 {
			t.Fatalf("accepted %v: %d", bad, resp.StatusCode)
		}
	}

	// 1. The start page posts the manifest to the organization's App
	//    settings, and only there.
	startURL, resp := start(map[string]any{"target": "github", "org": "acme", "name": "Gitrepo test", "base_url": ghWeb})
	if resp.StatusCode != 200 || startURL == "" {
		t.Fatalf("start: %d", resp.StatusCode)
	}
	page, body := get(browser, startURL)
	if csp := page.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action "+fake.srv.URL+";") {
		t.Fatalf("start page CSP: %q", csp)
	}
	action := html.UnescapeString(regexp.MustCompile(`action="([^"]+)"`).FindStringSubmatch(body)[1])
	if !strings.HasPrefix(action, ghWeb+"/organizations/acme/settings/apps/new?state=") {
		t.Fatalf("form action %q", action)
	}
	var manifest struct {
		Name        string            `json:"name"`
		Redirect    string            `json:"redirect_url"`
		Setup       string            `json:"setup_url"`
		Public      bool              `json:"public"`
		Permissions map[string]string `json:"default_permissions"`
		Hook        struct {
			Active bool `json:"active"`
		} `json:"hook_attributes"`
	}
	raw := html.UnescapeString(regexp.MustCompile(`name="manifest" value="([^"]+)"`).FindStringSubmatch(body)[1])
	if err := json.Unmarshal([]byte(raw), &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.Name != "Gitrepo test" || manifest.Redirect != e.cfg.PublicURL+"/auth/github-app/created" ||
		manifest.Setup != e.cfg.PublicURL+"/auth/github-app/installed" || manifest.Public || manifest.Hook.Active ||
		manifest.Permissions["contents"] != "write" || manifest.Permissions["administration"] != "write" || manifest.Permissions["workflows"] != "write" {
		t.Fatalf("manifest: %+v", manifest)
	}
	formState, _ := url.Parse(action)
	state := formState.Query().Get("state")

	// 2. GitHub creates the App and redirects back with a code.
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	fake.installApp("777", &key.PublicKey, map[string]int{})
	fake.mu.Lock()
	fake.app.slug, fake.app.owner, fake.app.pem, fake.app.codes = "gitrepo-test", "acme", pemKey, map[string]bool{"code-1": true, "code-2": true}
	fake.mu.Unlock()

	// A browser without the cookie (someone else's link) is refused.
	stranger := &http.Client{CheckRedirect: browser.CheckRedirect}
	resp, _ = get(stranger, "/auth/github-app/created?code=code-2&state="+url.QueryEscape(state))
	if loc := resp.Header.Get("Location"); !strings.Contains(loc, "github_app_error=") {
		t.Fatalf("a foreign browser completed the flow: %s", loc)
	}

	resp, _ = get(browser, "/auth/github-app/created?code=code-1&state="+url.QueryEscape(state))
	install, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != 302 || !strings.HasPrefix(install.String(), ghWeb+"/github-apps/gitrepo-test/installations/new?state=") {
		t.Fatalf("after creation: %d %s", resp.StatusCode, install)
	}
	// The target holds the App, not installed yet.
	var tg struct {
		Provider, Namespace string
		CredKind            string `json:"credential_kind"`
		AppID               string `json:"app_id"`
		Installation        string `json:"installation_id"`
		AppSlug             string `json:"app_slug"`
	}
	e.do(http.MethodGet, "/api/targets/github", nil, &tg)
	if tg.Provider != "github" || tg.CredKind != "github-app" || tg.AppID != "777" || tg.Installation != "" || tg.AppSlug != "gitrepo-test" || tg.Namespace != "acme" {
		t.Fatalf("target after creation: %+v", tg)
	}
	// The code works once.
	resp, _ = get(browser, "/auth/github-app/created?code=code-1&state="+url.QueryEscape(state))
	if !strings.Contains(resp.Header.Get("Location"), "github_app_error=") {
		t.Fatal("a code worked twice")
	}

	// 3. The App is installed; an installation of another App is refused.
	installState := install.Query().Get("state")
	resp, _ = get(browser, "/auth/github-app/installed?installation_id=999&setup_action=install&state="+url.QueryEscape(installState))
	if !strings.Contains(resp.Header.Get("Location"), "github_app_error=") {
		t.Fatalf("an unknown installation was accepted: %s", resp.Header.Get("Location"))
	}
	fake.mu.Lock()
	fake.app.installation["acme"] = 4242
	fake.mu.Unlock()
	resp, _ = get(browser, "/auth/github-app/installed?installation_id=4242&setup_action=install&state="+url.QueryEscape(installState))
	if loc := resp.Header.Get("Location"); loc != "/ui/#/targets?github_app=github" {
		t.Fatalf("after installation: %s", loc)
	}
	e.do(http.MethodGet, "/api/targets/github", nil, &tg)
	if tg.Installation != "4242" {
		t.Fatalf("installation not recorded: %+v", tg)
	}
	var check struct {
		OK       bool   `json:"ok"`
		Identity string `json:"identity"`
		Error    string `json:"error"`
	}
	e.do(http.MethodPost, "/api/targets/github/check", nil, &check)
	if !check.OK || !strings.Contains(check.Identity, "installation 4242") {
		t.Fatalf("check: %+v", check)
	}

	// The setup is in the audit log, without the key.
	var audit struct {
		Entries []struct {
			Action string `json:"action"`
			Detail string `json:"detail"`
		} `json:"entries"`
	}
	e.do(http.MethodGet, "/api/audit?action=github+app", nil, &audit)
	var created, installed bool
	for _, a := range audit.Entries {
		if strings.Contains(a.Detail, "PRIVATE KEY") {
			t.Fatal("the key is in the audit log")
		}
		created = created || strings.Contains(a.Detail, "created GitHub App gitrepo-test (777)")
		installed = installed || strings.Contains(a.Detail, "installed on acme (installation 4242)")
	}
	if !created || !installed {
		t.Fatalf("audit: %+v", audit.Entries)
	}

	// A name taken by now: refused at the start.
	if _, resp := start(map[string]any{"target": "github", "name": "again", "base_url": ghWeb}); resp.StatusCode != 409 {
		t.Fatalf("an existing target name: %d", resp.StatusCode)
	}
}
