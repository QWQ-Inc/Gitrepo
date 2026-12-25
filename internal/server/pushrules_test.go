package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwq-inc/gitrepo/internal/client"
)

// Push rules are enforced by the hub on every push, so mirrors only ever
// receive commits that comply; history accepted before a rule existed is
// left alone. Protection rules can limit who may push to a branch.
func TestPushRules(t *testing.T) {
	e := newEnv(t)
	e.do(http.MethodPost, "/api/targets", map[string]any{
		"name": "mirror-a", "provider": "generic", "url_template": e.remoteURL + "/a/{name}.git",
		"credential": map[string]any{"kind": "basic", "username": userA, "secret": passA},
	}, nil)
	e.do(http.MethodPost, "/api/bindings", map[string]any{"org": "acme", "target": "mirror-a"}, nil)
	var dev, ci, reader client.Token
	e.do(http.MethodPost, "/api/tokens", map[string]any{"name": "dev", "scopes": []string{"create"}}, &dev)
	e.do(http.MethodPost, "/api/tokens", map[string]any{"name": "ci", "scopes": []string{"write"}, "repos": []string{"acme/*"}}, &ci)
	e.do(http.MethodPost, "/api/tokens", map[string]any{"name": "reader", "scopes": []string{"read"}, "repos": []string{"acme/demo"}}, &reader)
	hub := e.hubURL(dev.Token, "acme/demo")
	mirror := e.remoteRepo("a/demo.git")

	work := filepath.Join(t.TempDir(), "work")
	e.run("", "init", "-q", "-b", "main", work)
	commit := func(msg string, files map[string]string) string {
		t.Helper()
		for p, c := range files {
			os.MkdirAll(filepath.Join(work, filepath.Dir(p)), 0o755)
			if err := os.WriteFile(filepath.Join(work, p), []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
			e.run(work, "add", p)
		}
		e.run(work, "commit", "-q", "--allow-empty", "-m", msg)
		return strings.TrimSpace(e.run(work, "rev-parse", "HEAD"))
	}
	// History from before the rules does not comply, and stays.
	old := commit("initial import", map[string]string{"a.txt": "1\n"})
	e.run(work, "push", "-q", hub, "main")

	// Bad rule sets are refused.
	for _, bad := range []map[string]any{
		{"name": "empty", "rules": map[string]any{}},
		{"name": "bad-re", "rules": map[string]any{"message_regex": "(open"}},
		{"name": "bad repos", "rules": map[string]any{"prevent_secrets": true}},
		{"name": "x", "repos": []string{"acme/[x"}, "rules": map[string]any{"prevent_secrets": true}},
	} {
		if err := e.api.Do(t.Context(), http.MethodPost, "/api/push-rules", bad, nil); err == nil {
			t.Fatalf("rule set %v was accepted", bad)
		}
	}
	e.do(http.MethodPost, "/api/push-rules", map[string]any{"name": "conventional", "repos": []string{"acme/*"}, "rules": map[string]any{
		"message_regex": `^(feat|fix|docs|chore)(\(.+\))?: .+`, "branch_regex": `^(main|feature/.+)$`,
	}}, nil)
	e.do(http.MethodPost, "/api/push-rules", map[string]any{"name": "hygiene", "rules": map[string]any{
		"prevent_secrets": true, "file_deny_regex": `\.exe$`, "max_file_size": 1000,
	}}, nil)
	e.do(http.MethodPost, "/api/push-rules", map[string]any{"name": "elsewhere", "repos": []string{"other/*"}, "rules": map[string]any{"require_signoff": true}}, nil)

	// The repository page names the rule sets that apply; readers of the
	// repository can read them (for gr hooks install), others cannot.
	if st := e.status("acme/demo"); strings.Join(st.PushRules, ",") != "conventional,hygiene" {
		t.Fatalf("repository view: %v", st.PushRules)
	}
	var sets struct {
		Sets []struct {
			Name string `json:"name"`
		} `json:"sets"`
	}
	getRules := func(token, slug string) int {
		req, _ := http.NewRequest(http.MethodGet, "http://"+e.hubAddr+"/api/repos/"+slug+"/push-rules", nil)
		if token != "" {
			req.SetBasicAuth("x", token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		json.Unmarshal(b, &sets)
		return resp.StatusCode
	}
	if code := getRules(reader.Token, "acme/demo"); code != 200 || len(sets.Sets) != 2 {
		t.Fatalf("reader: %d %+v", code, sets)
	}
	if code := getRules("", "acme/demo"); code != http.StatusUnauthorized {
		t.Fatalf("anonymous read of a private repository's rules: %d", code)
	}

	// A push that breaks the rules is refused with every reason, and
	// nothing reaches the hub or the mirror.
	bad1 := commit("fix stuff", map[string]string{"deploy/id_rsa": "x"})
	commit("feat: tool", map[string]string{"bin/tool.exe": "MZ", "big.bin": strings.Repeat("x", 2000)})
	out, err := gitCmd(work, "push", hub, "main", "main:hotfix")
	if err == nil {
		t.Fatalf("a push breaking the rules was accepted:\n%s", out)
	}
	for _, want := range []string{
		`"fix stuff": the message does not match`, "deploy/id_rsa looks like a secret", "bin/tool.exe matches the forbidden files",
		"big.bin is 2000 bytes", "branch hotfix: the name does not match", "gr hooks install",
	} {
		mustContain(t, out, want)
	}
	if strings.Contains(out, "initial import") {
		t.Fatalf("history from before the rules was checked:\n%s", out)
	}
	if e.refs(e.hubRepo("acme/demo"))["refs/heads/main"] != old || e.refs(mirror)["refs/heads/main"] != old {
		t.Fatal("a refused push changed main")
	}
	var audit auditPage
	e.do(http.MethodGet, "/api/audit?action=git+push+rejected", nil, &audit)
	if r := audit.find(func(r auditRow) bool { return r.Repo == "acme/demo" }); r == nil || r.Actor != "dev" || r.Status != 403 ||
		!strings.Contains(r.Detail, "main, hotfix: ") || !strings.Contains(r.Detail, "looks like a secret") {
		t.Fatalf("rejected push audit: %+v", audit.Entries)
	}

	// Fixed commits go through, to the mirror too.
	e.run(work, "reset", "-q", "--hard", old)
	good := commit("feat(api): add the tool", map[string]string{"src/tool.go": "package tool\n"})
	e.run(work, "push", "-q", hub, "main", "main:feature/tool")
	if e.refs(e.hubRepo("acme/demo"))["refs/heads/main"] != good || e.refs(mirror)["refs/heads/main"] != good {
		t.Fatal("a compliant push was not synced")
	}
	_ = bad1

	// A disabled rule set is not enforced; a merge commit's message is exempt.
	e.do(http.MethodPatch, "/api/push-rules/conventional", map[string]any{"enabled": false}, nil)
	commit("wip", nil)
	e.run(work, "push", "-q", hub, "main")
	e.do(http.MethodPatch, "/api/push-rules/conventional", map[string]any{"enabled": true}, nil)
	e.run(work, "checkout", "-q", "-b", "feature/x", good)
	commit("docs: x", nil)
	e.run(work, "checkout", "-q", "main")
	e.run(work, "merge", "-q", "--no-ff", "-m", "Merge branch 'feature/x'", "feature/x")
	e.run(work, "push", "-q", hub, "main")

	// Only ci may push to main once a protection rule says so.
	e.do(http.MethodPost, "/api/protections", map[string]any{"repos": "acme/*", "ref": "main", "deny_force": false, "deny_delete": false, "pushers": []string{"ci"}}, nil)
	if err := e.api.Do(t.Context(), http.MethodPost, "/api/protections", map[string]any{"repos": "*", "ref": "dev", "deny_force": false, "deny_delete": false}, nil); err == nil {
		t.Fatal("a protection rule that does nothing was accepted")
	}
	// Every reason is reported at once.
	base := strings.TrimSpace(e.run(work, "rev-parse", "HEAD"))
	commit("bump", nil)
	out, err = gitCmd(work, "push", hub, "main")
	if err == nil || !strings.Contains(out, "only ci may push") || !strings.Contains(out, `"bump": the message does not match`) {
		t.Fatalf("not every reason was reported: %v\n%s", err, out)
	}
	e.run(work, "reset", "-q", "--hard", base)
	commit("chore: bump", nil)
	out, err = gitCmd(work, "push", hub, "main")
	if err == nil || !strings.Contains(out, "only ci may push to it (you are dev)") {
		t.Fatalf("dev pushed to main: %v\n%s", err, out)
	}
	e.run(work, "push", "-q", hub, "main:feature/y") // other branches are open
	e.run(work, "push", "-q", e.hubURL(ci.Token, "acme/demo"), "main")

	// Changes to the rules are audited.
	e.do(http.MethodGet, "/api/audit?action=POST+/api/push-rules", nil, &audit)
	if r := audit.find(func(r auditRow) bool { return strings.HasPrefix(r.Detail, "push rule hygiene") }); r == nil {
		t.Fatalf("rule creation not audited: %+v", audit.Entries)
	}
	e.do(http.MethodDelete, "/api/push-rules/hygiene", nil, nil)
	if st := e.status("acme/demo"); strings.Join(st.PushRules, ",") != "conventional" {
		t.Fatalf("after removal: %v", st.PushRules)
	}
}
