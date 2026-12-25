package server_test

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/qwq-inc/gitrepo/internal/client"
)

// A credential-free pull address serves a stand-in with a confirmation
// code until an administrator approves it with that code; then it serves
// the repository read-only, only the approved branches (also to clients
// asking for protocol v2, which would let them fetch hidden commits by
// ID), optionally only to one network.
func TestPullAddresses(t *testing.T) {
	e := newEnv(t)
	ctx := t.Context()
	var dev client.Token
	e.do(http.MethodPost, "/api/tokens", map[string]any{"name": "dev", "scopes": []string{"create"}}, &dev)
	hub := e.hubURL(dev.Token, "acme/app")
	work := filepath.Join(t.TempDir(), "work")
	e.run("", "init", "-q", "-b", "main", work)
	e.commit(work, "a.txt", "public\n")
	e.run(work, "tag", "v1")
	e.run(work, "checkout", "-q", "-b", "secret")
	secretSHA := e.commit(work, "secret.txt", "classified\n")
	e.run(work, "checkout", "-q", "main")
	e.run(work, "push", "-q", hub, "main", "secret", "v1")
	if out, err := gitCmd("", "ls-remote", e.hubURL("", "acme/app")); err == nil {
		t.Fatalf("the repository is readable anonymously:\n%s", out)
	}

	// An account, to approve with a password.
	anon := client.New(e.cfg.PublicURL, "")
	var root sessionRes
	if err := anon.Do(ctx, http.MethodPost, "/api/auth/setup", map[string]string{"admin_token": adminToken, "username": "root", "password": "correct horse"}, &root); err != nil {
		t.Fatal(err)
	}
	rootC := client.New(e.cfg.PublicURL, root.Token)

	type request struct {
		IP    string `json:"ip"`
		Count int    `json:"count"`
	}
	type pullLink struct {
		ID         int64     `json:"id"`
		URL        string    `json:"url"`
		State      string    `json:"state"`
		Code       string    `json:"code"`
		Requests   []request `json:"requests"`
		LastUsedAt *string   `json:"last_used_at"`
	}
	var link pullLink
	e.do(http.MethodPost, "/api/repos/acme/app/pull-links", map[string]any{"note": "deploy", "branches": []string{"main"}}, &link)
	if !strings.Contains(link.URL, "/-/pull/") || !strings.HasSuffix(link.URL, "/acme/app.git") || link.State != "waiting" {
		t.Fatalf("created: %+v", link)
	}
	get := func() pullLink {
		t.Helper()
		var ls []pullLink
		e.do(http.MethodGet, "/api/repos/acme/app/pull-links", nil, &ls)
		if len(ls) != 1 || ls[0].URL != "" {
			t.Fatalf("list: %+v", ls)
		}
		return ls[0]
	}
	// Another repository or an unknown secret: not found.
	for _, u := range []string{strings.Replace(link.URL, "/acme/app.git", "/acme/other.git", 1), strings.Replace(link.URL, "/-/pull/", "/-/pull/x", 1)} {
		if out, err := gitCmd("", "ls-remote", u); err == nil || !strings.Contains(out, "not found") {
			t.Fatalf("%s: %v\n%s", u, err, out)
		}
	}

	// Waiting: a pull gets the stand-in, with the code, and is recorded.
	stub := filepath.Join(t.TempDir(), "stub")
	e.run("", "clone", "-q", link.URL, stub)
	note, err := os.ReadFile(filepath.Join(stub, "GITREPO-AUTHORIZE.md"))
	if err != nil {
		t.Fatal(err)
	}
	pending := get()
	if pending.State != "pending" || pending.Code == "" || !strings.Contains(string(note), pending.Code) ||
		len(pending.Requests) != 1 || pending.Requests[0].IP != "127.0.0.1" {
		t.Fatalf("pending: %+v\n%s", pending, note)
	}
	mustContain(t, e.run(stub, "log", "-1", "--format=%B"), pending.Code)
	if _, err := os.Stat(filepath.Join(stub, "a.txt")); err == nil {
		t.Fatal("the stand-in has the repository's files")
	}
	if out, err := gitCmd(work, "push", link.URL, "main:main"); err == nil || !strings.Contains(out, "read-only") {
		t.Fatalf("push to a pull address: %v\n%s", err, out)
	}
	lfsBatch := func(op string) int {
		body := `{"operation":"` + op + `","objects":[{"oid":"` + strings.Repeat("a", 64) + `","size":1}]}`
		resp, err := http.Post(link.URL+"/info/lfs/objects/batch", "application/vnd.git-lfs+json", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := lfsBatch("download"); code != http.StatusForbidden {
		t.Fatalf("LFS while waiting: %d", code)
	}

	// Approving needs the code, the right repository and (for an
	// account) the password.
	approve := func(body map[string]any) int {
		return statusOf(rootC.Do(ctx, http.MethodPost, "/api/pull-links/"+itoa(link.ID)+"/approve", body, nil))
	}
	for want, body := range map[int]map[string]any{
		400: {"code": "AAAA-AAAA", "password": "correct horse"},
		403: {"code": pending.Code},
		401: {"code": pending.Code, "password": "wrong horse"},
		402: {"code": pending.Code, "repo": "acme/other", "password": "correct horse"},
	} {
		got := approve(body)
		if want == 401 {
			want = 403 // a wrong password
		}
		if want == 402 {
			want = 400 // another repository
		}
		if got != want {
			t.Fatalf("approve %v: %d, want %d", body, got, want)
		}
	}
	typed := strings.ToLower(strings.ReplaceAll(pending.Code, "-", " "))
	if got := approve(map[string]any{"code": typed, "repo": "acme/app", "password": "correct horse", "branches": []string{"main"}}); got != 0 {
		t.Fatalf("approve: %d", got)
	}
	if got := approve(map[string]any{"code": pending.Code, "password": "correct horse"}); got != http.StatusConflict {
		t.Fatalf("approved twice: %d", got)
	}

	// Approved: the repository, read-only, main only.
	refsOf := func(args ...string) []string {
		t.Helper()
		out, err := gitCmd("", append(args, "ls-remote", link.URL)...)
		if err != nil {
			t.Fatalf("ls-remote: %v\n%s", err, out)
		}
		var refs []string
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			if f := strings.Fields(l); len(f) == 2 {
				refs = append(refs, f[1])
			}
		}
		sort.Strings(refs)
		return refs
	}
	for _, v := range []string{"0", "2"} {
		if got := strings.Join(refsOf("-c", "protocol.version="+v), " "); got != "HEAD refs/heads/main" {
			t.Fatalf("protocol v%s advertises %s", v, got)
		}
	}
	clone := filepath.Join(t.TempDir(), "clone")
	e.run("", "-c", "protocol.version=2", "clone", "-q", "--depth", "1", link.URL, clone)
	if b, _ := os.ReadFile(filepath.Join(clone, "a.txt")); string(b) != "public\n" {
		t.Fatalf("clone: %q", b)
	}
	if out, err := gitCmd(clone, "-c", "protocol.version=2", "fetch", link.URL, secretSHA); err == nil {
		t.Fatalf("a hidden commit was fetched by its ID:\n%s", out)
	}
	if l := get(); l.State != "active" || l.Code != "" || l.LastUsedAt == nil {
		t.Fatalf("active: %+v", l)
	}
	if code := lfsBatch("download"); code != http.StatusOK {
		t.Fatalf("LFS download batch: %d", code)
	}
	if code := lfsBatch("upload"); code != http.StatusForbidden {
		t.Fatalf("LFS upload batch: %d", code)
	}

	// Settings can change later: tags, other branches (HEAD hidden when
	// it points elsewhere), the network, on and off.
	patch := func(body map[string]any) {
		t.Helper()
		e.do(http.MethodPatch, "/api/pull-links/"+itoa(link.ID), body, nil)
	}
	patch(map[string]any{"tags": true})
	if got := strings.Join(refsOf(), " "); got != "HEAD refs/heads/main refs/tags/v1" {
		t.Fatalf("with tags: %s", got)
	}
	patch(map[string]any{"branches": []string{"secret"}, "tags": false})
	if got := strings.Join(refsOf(), " "); got != "refs/heads/secret" {
		t.Fatalf("another branch: %s", got)
	}
	patch(map[string]any{"branches": []string{"main"}, "allowed_ip": "10.1.2.3"})
	if out, err := gitCmd("", "ls-remote", link.URL); err == nil || !strings.Contains(out, "not allowed from 127.0.0.1") {
		t.Fatalf("another network: %v\n%s", err, out)
	}
	patch(map[string]any{"allowed_ip": "127.0.0.0/8"})
	refsOf()
	if err := e.api.Do(ctx, http.MethodPatch, "/api/pull-links/"+itoa(link.ID), map[string]any{"allowed_ip": "somewhere"}, nil); statusOf(err) != 400 {
		t.Fatalf("a bad network: %v", err)
	}
	patch(map[string]any{"enabled": false})
	if out, err := gitCmd("", "ls-remote", link.URL); err == nil || !strings.Contains(out, "disabled") {
		t.Fatalf("disabled: %v\n%s", err, out)
	}
	patch(map[string]any{"enabled": true})
	refsOf()

	// Approval is audited, with where the pulls came from.
	var audit auditPage
	e.do(http.MethodGet, "/api/audit?action=POST+/api/pull-links/{id}/approve", nil, &audit)
	if r := audit.find(func(r auditRow) bool { return r.Actor == "user:root" && r.Status == 200 && r.Repo == "acme/app" }); r == nil || !strings.Contains(r.Detail, "pulled before from 127.0.0.1") {
		t.Fatalf("approval audit: %+v", audit.Entries)
	}

	e.do(http.MethodDelete, "/api/pull-links/"+itoa(link.ID), nil, nil)
	if out, err := gitCmd("", "ls-remote", link.URL); err == nil || !strings.Contains(out, "not found") {
		t.Fatalf("deleted: %v\n%s", err, out)
	}
}
