package pushrules

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type repo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T) *repo {
	r := &repo{t: t, dir: t.TempDir()}
	r.git("init", "-q", "-b", "main")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	c := exec.Command("git", args...)
	c.Dir = r.dir
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := c.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *repo) commit(email, msg string, files map[string]string) string {
	r.t.Helper()
	for p, content := range files {
		full := filepath.Join(r.dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
		r.git("add", p)
	}
	r.git("-c", "user.name=Dev", "-c", "user.email="+email, "commit", "-q", "--allow-empty", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

func (r *repo) check(sets []Set, updates ...Update) []string {
	r.t.Helper()
	problems, err := Check(context.Background(), sets, Push{Dir: r.dir, Updates: updates, Exclude: []string{"refs/tags/base"}})
	if err != nil {
		r.t.Fatal(err)
	}
	return problems
}

const zero = "0000000000000000000000000000000000000000"

func has(problems []string, sub string) bool {
	for _, p := range problems {
		if strings.Contains(p, sub) {
			return true
		}
	}
	return false
}

func TestCommitRules(t *testing.T) {
	r := newRepo(t)
	r.commit("old@elsewhere.org", "whatever, before the rules", nil)
	r.git("tag", "base")
	r.commit("dev@example.com", "feat: one\n\nSigned-off-by: Dev <dev@example.com>", nil)
	r.commit("dev@example.com", "WIP fixing", nil)
	r.git("checkout", "-q", "-b", "side")
	r.commit("eve@evil.org", "fix(api): two\n\nSigned-off-by: Eve <eve@evil.org>", nil)
	r.git("checkout", "-q", "main")
	r.git("-c", "user.name=Dev", "-c", "user.email=dev@example.com", "merge", "-q", "--no-ff", "-m", "Merge branch 'side'", "side")
	head := r.git("rev-parse", "HEAD")
	sets := []Set{{Name: "conventional", Rules: Rules{
		MessageRegex: `^(feat|fix|docs|chore)(\([\w./-]+\))?: .+`, MessageDenyRegex: `(?i)\bwip\b`,
		RequireSignoff: true, AuthorEmailRegex: `@example\.com$`,
	}}}
	p := r.check(sets, Update{Ref: "refs/heads/main", Old: zero, New: head})
	switch {
	case !has(p, `"WIP fixing": the message does not match`):
		t.Errorf("message regex: %v", p)
	case !has(p, `"WIP fixing": the message matches the forbidden`):
		t.Errorf("deny regex: %v", p)
	case !has(p, `"WIP fixing": no Signed-off-by`):
		t.Errorf("sign-off: %v", p)
	case !has(p, "author eve@evil.org does not match"):
		t.Errorf("author e-mail: %v", p)
	case has(p, "Merge branch"):
		t.Errorf("a merge commit's message was checked: %v", p)
	case has(p, "before the rules") || has(p, "old@elsewhere.org"):
		t.Errorf("an excluded (already published) commit was checked: %v", p)
	case has(p, `"feat: one"`):
		t.Errorf("a compliant commit was reported: %v", p)
	}
	// The message check of the commit-msg hook.
	if p, _ := CheckMessage(sets, "feat: ok\n\nSigned-off-by: Dev <dev@example.com>"); len(p) != 0 {
		t.Errorf("compliant message: %v", p)
	}
	if p, _ := CheckMessage(sets, "update stuff"); len(p) != 2 {
		t.Errorf("bad message: %v", p)
	}
}

func TestNameAndFileRules(t *testing.T) {
	r := newRepo(t)
	r.commit("dev@example.com", "base", nil)
	r.git("tag", "base")
	key := "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----\n"
	head := r.commit("dev@example.com", "add things", map[string]string{
		"config/.env":           "A=1",
		".env.example":          "A=",
		"deploy/id_ed25519":     "x",
		"build/app.exe":         "MZ",
		"docs/readme.md":        "hello",
		"scripts/setup.sh":      "echo " + key,
		"big.bin":               strings.Repeat("x", 3000),
		"notes/token.txt":       "token ghp_" + strings.Repeat("a", 36),
		"src/main.go":           "package main",
		"dir with space/ok.txt": "fine",
	})
	r.commit("dev@example.com", "remove the key file", nil)
	r.git("rm", "-q", "deploy/id_ed25519")
	r.git("-c", "user.name=Dev", "-c", "user.email=dev@example.com", "commit", "-q", "-m", "rm key")
	head = r.git("rev-parse", "HEAD")
	sets := []Set{{Name: "files", Rules: Rules{
		BranchRegex: `^(main|feature/.+)$`, TagRegex: `^v\d+\.\d+\.\d+$`,
		FileDenyRegex: `\.exe$`, PreventSecrets: true, MaxFileSize: 2000,
	}}}
	p := r.check(sets,
		Update{Ref: "refs/heads/feature/x", Old: zero, New: head},
		Update{Ref: "refs/heads/hotfix", Old: zero, New: head},
		Update{Ref: "refs/tags/v1.2.3", Old: zero, New: head},
		Update{Ref: "refs/tags/latest", Old: zero, New: head},
	)
	for _, want := range []string{
		"branch hotfix: the name does not match", "tag latest: the name does not match",
		"build/app.exe matches the forbidden files", "config/.env looks like a secret", "deploy/id_ed25519 looks like a secret",
		"scripts/setup.sh contains a private key", "notes/token.txt contains a GitHub token", "big.bin is 3000 bytes",
	} {
		if !has(p, want) {
			t.Errorf("missing %q in %v", want, p)
		}
	}
	for _, not := range []string{"feature/x", "v1.2.3", ".env.example", "docs/readme.md", "src/main.go", "ok.txt"} {
		if has(p, not) {
			t.Errorf("%q was reported: %v", not, p)
		}
	}
	// Updating an existing branch with a non-matching name is fine.
	if p := r.check([]Set{{Name: "n", Rules: Rules{BranchRegex: `^main$`}}}, Update{Ref: "refs/heads/legacy", Old: head, New: head}); len(p) != 0 {
		t.Errorf("an existing branch's name was checked: %v", p)
	}
	// The report is capped.
	many := r.check([]Set{{Name: "a", Rules: Rules{FileDenyRegex: `.`}}}, Update{Ref: "refs/heads/main", Old: zero, New: head})
	if !strings.HasPrefix(many[len(many)-1], "… and") && len(many) > 20 {
		t.Errorf("not capped: %d", len(many))
	}
}

func TestValidate(t *testing.T) {
	if err := (Rules{}).Validate(); err == nil {
		t.Error("an empty rule set was accepted")
	}
	if err := (Rules{MessageRegex: "(unclosed"}).Validate(); err == nil {
		t.Error("a bad regex was accepted")
	}
	if err := (Rules{PreventSecrets: true}).Validate(); err != nil {
		t.Error(err)
	}
	for p, want := range map[string]bool{
		"id_rsa": true, "a/b/.env": true, ".env.local": true, ".env.example": false, "x.pfx": true, "home/.aws/credentials": true,
		"README.md": false, "id_rsa.pub": false, "keys.go": false,
	} {
		if SecretFile(p) != want {
			t.Errorf("SecretFile(%q) = %v", p, !want)
		}
	}
}
