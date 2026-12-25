package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwq-inc/gitrepo/internal/pushrules"
)

func TestHubOf(t *testing.T) {
	for in, want := range map[string][2]string{
		"https://git.example.com/acme/app.git":        {"https://git.example.com", "acme/app"},
		"https://x:tok@git.example.com/acme/app":      {"https://git.example.com", "acme/app"},
		"http://127.0.0.1:8080/acme/app.git":          {"http://127.0.0.1:8080", "acme/app"},
		"https://example.com/gitrepo/acme/app.git":    {"https://example.com/gitrepo", "acme/app"},
		"ssh://git@git.example.com:2222/acme/app.git": {"https://git.example.com", "acme/app"},
		"git@git.example.com:acme/app.git":            {"https://git.example.com", "acme/app"},
	} {
		base, slug, err := hubOf(in)
		if err != nil || base != want[0] || slug != want[1] {
			t.Errorf("hubOf(%q) = %q, %q, %v", in, base, slug, err)
		}
	}
	if _, _, err := hubOf("/srv/repo.git"); err == nil {
		t.Error("a local path was taken for a hub")
	}
}

func TestCleanMessage(t *testing.T) {
	msg := "feat: x\n\nbody\n# Please enter the commit message\n# ------------------------ >8 ------------------------\ndiff --git a b\n"
	if got := cleanMessage(msg); got != "feat: x\n\nbody" {
		t.Errorf("cleanMessage: %q", got)
	}
}

// The local checks read the rules of the hub behind the remote and apply
// them to what a push would send (only commits the hub lacks) and to
// commit messages; the hooks gr hooks install writes call them.
func TestLocalChecks(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/repos/acme/demo/push-rules" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		json.NewEncoder(w).Encode(map[string]any{"sets": []pushrules.Set{{Name: "conv", Rules: pushrules.Rules{
			MessageRegex: `^(feat|fix): .+`, PreventSecrets: true,
		}}}})
	}))
	defer srv.Close()

	dir := t.TempDir()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GITREPO_TOKEN", "")
	git := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_AUTHOR_NAME=D", "GIT_AUTHOR_EMAIL=d@x", "GIT_COMMITTER_NAME=D", "GIT_COMMITTER_EMAIL=d@x")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("remote", "add", "hub", strings.Replace(srv.URL, "http://", "http://x:secret@", 1)+"/acme/demo.git")
	git("commit", "-q", "--allow-empty", "-m", "old, already on the hub")
	published := git("rev-parse", "HEAD")
	git("update-ref", "refs/remotes/hub/main", published)
	t.Chdir(dir)

	push := func() error {
		head := git("rev-parse", "HEAD")
		return checkPrePush("hub", strings.NewReader("refs/heads/main "+head+" refs/heads/main "+published+"\n"))
	}
	git("commit", "-q", "--allow-empty", "-m", "feat: fine")
	if err := push(); err != nil {
		t.Fatalf("a compliant push was refused: %v", err)
	}
	if auth == "" || !strings.HasPrefix(auth, "Basic ") {
		t.Fatalf("the remote's credentials were not used: %q", auth)
	}
	os.WriteFile(filepath.Join(dir, ".env"), []byte("A=1"), 0o644)
	git("add", ".env")
	git("commit", "-q", "-m", "update")
	if err := push(); err == nil {
		t.Fatal("a push breaking the rules passed the local check")
	}
	// Pushes to other remotes are not checked.
	if err := checkPrePush("origin", strings.NewReader("refs/heads/main "+git("rev-parse", "HEAD")+" refs/heads/main "+zeroID+"\n")); err != nil {
		t.Fatalf("a push to another remote was checked: %v", err)
	}
	// The rules are cached: the hub is not asked again.
	auth = ""
	msg := filepath.Join(dir, "MSG")
	os.WriteFile(msg, []byte("fix: ok\n# comment\n"), 0o644)
	if err := checkCommitMsg(msg); err != nil {
		t.Fatalf("a compliant message: %v", err)
	}
	os.WriteFile(msg, []byte("whatever\n"), 0o644)
	if err := checkCommitMsg(msg); err == nil {
		t.Fatal("a bad message passed")
	}
	if auth != "" {
		t.Fatal("the cached rules were not used")
	}
	// An unreachable hub does not block work: the hub checks anyway.
	srv.Close()
	os.Remove(filepath.Join(dir, ".git", "gitrepo", "push-rules.json"))
	if err := checkCommitMsg(msg); err != nil {
		t.Fatalf("an unreachable hub blocked a commit: %v", err)
	}
}
