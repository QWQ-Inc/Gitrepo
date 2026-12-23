package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/qwq-inc/gitrepo/internal/store"
)

// Creating a GitHub App from a manifest (GitHub's "app manifest flow"):
// the browser posts a manifest to GitHub, the person confirms there,
// GitHub redirects back with a one-time code, and the code buys the new
// App's ID and private key. The App is then installed on an account, and
// GitHub redirects back once more with the installation's ID.

// AppPermissions are what a mirror App needs: push branches, tags and
// workflow files (contents, workflows), create repositories and change
// their settings and visibility (administration), read metadata.
var AppPermissions = map[string]string{
	"contents":       "write",
	"workflows":      "write",
	"administration": "write",
	"metadata":       "read",
}

// AppManifest is the manifest Gitrepo registers an App with. The App
// receives no webhooks: Gitrepo only calls GitHub.
func AppManifest(name, publicURL string) map[string]any {
	base := strings.TrimRight(publicURL, "/")
	return map[string]any{
		"name":        name,
		"url":         base,
		"description": "Gitrepo mirrors repositories from " + base + " to GitHub.",
		"public":      false,
		"hook_attributes": map[string]any{
			"url":    base + "/",
			"active": false,
		},
		"redirect_url":        base + "/auth/github-app/created",
		"setup_url":           base + "/auth/github-app/installed",
		"setup_on_update":     true,
		"default_permissions": AppPermissions,
		"default_events":      []string{},
	}
}

// AppManifestURL is where the manifest form is posted: the organization's
// App settings, or the signed-in user's.
func AppManifestURL(t *store.Target, org, state string) string {
	g := &GitHub{}
	u := g.web(t) + "/settings/apps/new"
	if org != "" {
		u = g.web(t) + "/organizations/" + url.PathEscape(org) + "/settings/apps/new"
	}
	return u + "?state=" + url.QueryEscape(state)
}

// WebOrigin is the scheme and host the manifest form is posted to.
func WebOrigin(t *store.Target) string {
	u, err := url.Parse((&GitHub{}).web(t))
	if err != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// CreatedApp is a newly registered App.
type CreatedApp struct {
	ID      json.Number `json:"id"`
	Slug    string      `json:"slug"`
	Name    string      `json:"name"`
	HTMLURL string      `json:"html_url"`
	PEM     string      `json:"pem"`
	Owner   struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"owner"`
}

// ConvertAppManifest exchanges the code from GitHub's redirect for the new
// App (the code works once, within an hour).
func ConvertAppManifest(ctx context.Context, t *store.Target, code string) (*CreatedApp, error) {
	g := &GitHub{}
	h := g.headers("")
	delete(h, "Authorization")
	var out CreatedApp
	if _, err := doJSON(ctx, http.MethodPost, g.api(t)+"/app-manifests/"+url.PathEscape(code)+"/conversions", h, nil, &out); err != nil {
		return nil, fmt.Errorf("finish creating the GitHub App: %w", err)
	}
	if out.ID.String() == "" || out.PEM == "" || out.Slug == "" {
		return nil, errors.New("GitHub did not return the new App's ID and private key")
	}
	if _, err := ParseAppKey(out.PEM); err != nil {
		return nil, err
	}
	return &out, nil
}

// AppInstallURL is where the App is installed on an account.
func AppInstallURL(t *store.Target, slug, state string) string {
	g := &GitHub{}
	path := "/apps/"
	if g.web(t) != "https://github.com" {
		path = "/github-apps/" // GitHub Enterprise Server
	}
	u := g.web(t) + path + url.PathEscape(slug) + "/installations/new"
	if state != "" {
		u += "?state=" + url.QueryEscape(state)
	}
	return u
}

// AppInstallationAccount checks that installation id belongs to the
// target's App and returns the account it is installed on.
func AppInstallationAccount(ctx context.Context, t *store.Target, keyPEM, id string) (string, error) {
	g := &GitHub{}
	h, err := g.appHeaders(t, keyPEM)
	if err != nil {
		return "", err
	}
	var out struct {
		AppID   json.Number `json:"app_id"`
		Account struct {
			Login string `json:"login"`
		} `json:"account"`
	}
	if _, err := doJSON(ctx, http.MethodGet, g.api(t)+"/app/installations/"+url.PathEscape(id), h, nil, &out); err != nil {
		return "", fmt.Errorf("github app %s: installation %s: %w", t.AppID, id, err)
	}
	if out.AppID.String() != "" && out.AppID.String() != t.AppID {
		return "", fmt.Errorf("installation %s belongs to another App", id)
	}
	if out.Account.Login == "" {
		return "", fmt.Errorf("installation %s has no account", id)
	}
	return out.Account.Login, nil
}
