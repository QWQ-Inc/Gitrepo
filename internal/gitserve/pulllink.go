package gitserve

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/qwq-inc/gitrepo/internal/auth"
	"github.com/qwq-inc/gitrepo/internal/lfs"
	"github.com/qwq-inc/gitrepo/internal/registry"
	"github.com/qwq-inc/gitrepo/internal/store"
)

// Credential-free pull addresses: /-/pull/<secret>/<org>/<name>.git, for
// deploy platforms that can only clone a URL. "-" cannot be an
// organization, so these never collide with repository paths.
//
// Until an administrator approves an address it serves a stand-in
// repository whose single file (and commit message) carries a
// confirmation code, and remembers who pulled; the administrator enters
// that code to approve it. Approved, it serves the repository read-only,
// limited to its branches (and tags), optionally to one network.

// PullPrefix is where pull addresses live.
const PullPrefix = "/-/pull/"

// PullCodeTTL is how long a confirmation code stays valid; a pull after
// that gets a new one.
const PullCodeTTL = 24 * time.Hour

// NewPullSecret returns a new secret for a pull address.
func NewPullSecret() string {
	b := make([]byte, 20)
	rand.Read(b)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
}

// HashPullSecret is what is stored of a secret.
func HashPullSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// PullURL is the address of a secret.
func PullURL(publicURL, secret, slug string) string {
	return strings.TrimRight(publicURL, "/") + PullPrefix + secret + "/" + slug + ".git"
}

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

func newPullCode() string {
	b := make([]byte, 8)
	rand.Read(b)
	out := make([]byte, 0, 9)
	for i, c := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, codeAlphabet[int(c)%len(codeAlphabet)])
	}
	return string(out)
}

// NormalizePullCode makes a code typed by a person comparable.
func NormalizePullCode(code string) string {
	code = strings.ToUpper(strings.Join(strings.Fields(code), ""))
	code = strings.ReplaceAll(code, "-", "")
	if len(code) == 8 {
		code = code[:4] + "-" + code[4:]
	}
	return code
}

var branchName = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]{0,199}$`)

// ValidBranchName checks a branch name a pull address may serve.
func ValidBranchName(b string) bool {
	return branchName.MatchString(b) && !strings.Contains(b, "..") && !strings.Contains(b, "//") &&
		!strings.HasSuffix(b, "/") && !strings.HasSuffix(b, ".lock") && !strings.HasSuffix(b, ".")
}

// IPAllowed reports whether client is allowed by an address restriction
// (an address or a CIDR network; empty allows everyone).
func IPAllowed(allowed, client string) bool {
	if allowed == "" {
		return true
	}
	addr, err := netip.ParseAddr(client)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if p, err := netip.ParsePrefix(allowed); err == nil {
		return p.Contains(addr)
	}
	if a, err := netip.ParseAddr(allowed); err == nil {
		return a.Unmap() == addr
	}
	return false
}

func (s *Server) servePull(w http.ResponseWriter, r *http.Request) {
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, PullPrefix), "/", 4)
	notFound := func() { http.Error(w, "gitrepo: repository not found", http.StatusNotFound) }
	if len(parts) < 4 || parts[0] == "" {
		notFound()
		return
	}
	secret, slug, rest := parts[0], parts[1]+"/"+strings.TrimSuffix(parts[2], ".git"), parts[3]
	if _, _, err := registry.ParseSlug(slug); err != nil || s.Upstream != "" {
		notFound() // edges do not serve pull addresses
		return
	}
	var service string
	lfsBatch := false
	switch {
	case rest == "info/refs" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		service = r.URL.Query().Get("service")
		if service == svcReceive {
			http.Error(w, "gitrepo: a pull address is read-only", http.StatusForbidden)
			return
		}
		if service != svcUpload {
			http.Error(w, "gitrepo: the dumb HTTP protocol is not supported; use a git client with smart HTTP", http.StatusForbidden)
			return
		}
	case rest == svcUpload && r.Method == http.MethodPost:
		service = svcUpload
	case rest == svcReceive:
		http.Error(w, "gitrepo: a pull address is read-only", http.StatusForbidden)
		return
	case rest == "info/lfs/objects/batch" && r.Method == http.MethodPost:
		lfsBatch = true
	default:
		notFound()
		return
	}

	ctx := r.Context()
	link, err := s.Store.GetPullLinkBySecret(ctx, HashPullSecret(secret))
	if errors.Is(err, store.ErrNotFound) {
		notFound()
		return
	}
	if err != nil {
		s.Log.Error("load pull address", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	repo, err := s.Store.GetRepo(ctx, link.RepoID)
	if err != nil || repo.Slug != slug {
		notFound()
		return
	}
	if !link.Enabled {
		http.Error(w, "gitrepo: this pull address is disabled", http.StatusForbidden)
		return
	}
	client := ClientAddr(r, s.TrustedProxies)

	if !link.Approved() {
		if lfsBatch {
			http.Error(w, "gitrepo: this pull address is not authorized yet", http.StatusForbidden)
			return
		}
		code, at, err := s.pullCode(ctx, link)
		if err != nil {
			s.Log.Error("pull address code", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		if rest == "info/refs" {
			if err := s.Store.NotePullRequest(ctx, link.ID, client, r.UserAgent()); err != nil {
				s.Log.Error("record pull request", "err", err)
			}
			s.Log.Info("pull address awaiting approval", "repo", slug, "pull_address", link.ID, "code", code, "client", client, "agent", r.UserAgent())
		}
		root, err := s.pullStub(ctx, link, repo, code, at)
		if err != nil {
			s.Log.Error("build pull address stand-in", "err", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		env := []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "HOME=" + s.HomeDir, "XDG_CONFIG_HOME=" + s.HomeDir}
		s.runPullBackend(w, r, "/stub.git/"+rest, service, env)
		return
	}

	if !IPAllowed(link.AllowedIP, client) {
		http.Error(w, "gitrepo: this pull address is not allowed from "+client, http.StatusForbidden)
		return
	}
	if rest == "info/refs" {
		if err := s.Store.NotePullUse(ctx, link.ID, client); err != nil {
			s.Log.Error("record pull", "err", err)
		}
	}
	if lfsBatch {
		// Downloads only; the links in the answer carry their own signed
		// tokens and go to the repository's usual address.
		r.Header.Del("Authorization")
		srv := *s.LFS
		srv.Auth = func(_ *http.Request, _ string, write bool) error {
			if write {
				return fmt.Errorf("%w: a pull address is read-only", lfs.ErrForbidden)
			}
			return nil
		}
		srv.Serve(w, r, lfs.Repo{Slug: slug, ID: repo.ID, Dir: s.Registry.Path(slug)}, "objects/batch")
		return
	}
	p := &auth.Principal{Name: fmt.Sprintf("pull-address:%d", link.ID), Scopes: []string{auth.ScopeRead}, Repos: []string{slug}}
	env := append([]string{
		"GIT_PROJECT_ROOT=" + s.ReposDir,
		"GIT_HTTP_EXPORT_ALL=1",
	}, s.gitEnv(ctx, repo, p, false, false, append([]string{"http.receivepack", "false", "http.uploadpack", "true"}, s.pullHideRefs(link, slug)...)...)...)
	s.runPullBackend(w, r, "/"+slug+".git/"+rest, service, env)
}

// runPullBackend serves a pull with git protocol v0: in v2 a client may
// fetch any object by its ID, hidden branches included, while v0 only
// serves what is reachable from the refs it advertised. (The pack-objects
// hook refuses such objects too; v0 keeps addresses safe without it.)
func (s *Server) runPullBackend(w http.ResponseWriter, r *http.Request, pathInfo, service string, env []string) {
	r.Header.Del("Git-Protocol")
	if strings.HasSuffix(pathInfo, "/info/refs") {
		r.URL.RawQuery = "service=" + service
	} else {
		r.URL.RawQuery = ""
	}
	RunBackend(w, r, s.GitBin, pathInfo, env, s.Log)
}

// pullHideRefs hides what an address does not serve.
func (s *Server) pullHideRefs(link *store.PullLink, slug string) []string {
	var cfg []string
	if len(link.Branches) > 0 {
		cfg = append(cfg, "uploadpack.hideRefs", "refs/heads/")
		for _, b := range link.Branches {
			cfg = append(cfg, "uploadpack.hideRefs", "!refs/heads/"+b)
		}
		head, _ := os.ReadFile(filepath.Join(s.Registry.Path(slug), "HEAD"))
		target := strings.TrimPrefix(strings.TrimSpace(string(head)), "ref: refs/heads/")
		served := false
		for _, b := range link.Branches {
			served = served || b == target
		}
		if !served {
			cfg = append(cfg, "uploadpack.hideRefs", "HEAD")
		}
	}
	if !link.Tags {
		cfg = append(cfg, "uploadpack.hideRefs", "refs/tags/")
	}
	return cfg
}

// pullCode returns the confirmation code of a waiting address, making a
// new one when there is none or it expired.
func (s *Server) pullCode(ctx context.Context, link *store.PullLink) (string, int64, error) {
	for i := 0; i < 3; i++ {
		if link.Code != "" && time.Since(time.UnixMilli(link.CodeAt)) < PullCodeTTL {
			return link.Code, link.CodeAt, nil
		}
		code, at := newPullCode(), store.Now()
		ok, err := s.Store.SetPullCode(ctx, link.ID, link.Code, code, at)
		if err != nil {
			return "", 0, err
		}
		if ok {
			s.RemovePullStubs(link.ID)
			return code, at, nil
		}
		// Another pull made one at the same time: use that.
		if link, err = s.Store.GetPullLink(ctx, link.ID); err != nil {
			return "", 0, err
		}
		if link.Approved() {
			return "", 0, errors.New("approved meanwhile")
		}
	}
	return "", 0, errors.New("the confirmation code keeps changing")
}

// RemovePullStubs deletes the stand-in repositories of an address.
func (s *Server) RemovePullStubs(id int64) {
	if s.StubsDir == "" {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(s.StubsDir, fmt.Sprintf("%d-*", id)))
	for _, m := range matches {
		os.RemoveAll(m)
	}
}

const stubFile = "GITREPO-AUTHORIZE.md"

// pullStub builds (once) the stand-in repository a waiting address
// serves, and returns the directory holding it as stub.git.
func (s *Server) pullStub(ctx context.Context, link *store.PullLink, repo *store.Repo, code string, at int64) (string, error) {
	if s.StubsDir == "" {
		return "", errors.New("no directory for stand-in repositories")
	}
	root := filepath.Join(s.StubsDir, fmt.Sprintf("%d-%s", link.ID, code))
	if _, err := os.Stat(filepath.Join(root, "stub.git", "gitrepo-ready")); err == nil {
		return root, nil
	}
	if err := os.MkdirAll(s.StubsDir, 0o700); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(s.StubsDir, "build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	dir := filepath.Join(tmp, "stub.git")
	when := fmt.Sprintf("@%d +0000", at/1000)
	run := func(stdin string, args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, s.GitBin, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+s.HomeDir, "XDG_CONFIG_HOME="+s.HomeDir,
			"GIT_AUTHOR_NAME=Gitrepo", "GIT_AUTHOR_EMAIL=gitrepo@localhost", "GIT_AUTHOR_DATE="+when,
			"GIT_COMMITTER_NAME=Gitrepo", "GIT_COMMITTER_EMAIL=gitrepo@localhost", "GIT_COMMITTER_DATE="+when)
		cmd.Stdin = strings.NewReader(stdin)
		out, err := cmd.Output()
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				return "", fmt.Errorf("git %s: %v: %s", args[0], err, ee.Stderr)
			}
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}
	if err := exec.CommandContext(ctx, s.GitBin, "init", "-q", "--bare", dir).Run(); err != nil {
		return "", fmt.Errorf("git init: %w", err)
	}
	blob, err := run(stubText(s.PublicURL, repo.Slug, code), "hash-object", "-w", "--stdin")
	if err != nil {
		return "", err
	}
	tree, err := run("100644 blob "+blob+"\t"+stubFile+"\n", "mktree")
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf("Gitrepo: 拉取地址等待授权，确认码 %s\n\nThis pull address of %s is waiting for approval; confirmation code %s.\nSee %s.\n", code, repo.Slug, code, stubFile)
	commit, err := run(msg, "commit-tree", tree)
	if err != nil {
		return "", err
	}
	// The branches a deploy platform may ask for.
	branches := append([]string{"main", "master"}, link.Branches...)
	if head, err := os.ReadFile(filepath.Join(s.Registry.Path(repo.Slug), "HEAD")); err == nil {
		branches = append(branches, strings.TrimPrefix(strings.TrimSpace(string(head)), "ref: refs/heads/"))
	}
	for _, b := range branches {
		if ValidBranchName(b) {
			if _, err := run("", "update-ref", "refs/heads/"+b, commit); err != nil {
				return "", err
			}
		}
	}
	head := "main"
	if len(link.Branches) > 0 {
		head = link.Branches[0]
	}
	if _, err := run("", "symbolic-ref", "HEAD", "refs/heads/"+head); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "gitrepo-ready"), nil, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, root); err != nil {
		if _, serr := os.Stat(filepath.Join(root, "stub.git", "gitrepo-ready")); serr == nil {
			return root, nil // built by a concurrent pull
		}
		return "", err
	}
	return root, nil
}

func stubText(publicURL, slug, code string) string {
	console := strings.TrimRight(publicURL, "/") + "/ui/#/repo/" + slug + "?tab=deploy"
	return fmt.Sprintf(`# 这个拉取地址还没有授权

- 仓库：%[1]s
- 确认码：**%[2]s**

这是 Gitrepo 的免凭据拉取地址。管理员授权之前，它只提供这个说明文件，不提供仓库的内容。

授权步骤：

1. 登录 Gitrepo 控制台，打开仓库 %[1]s 的“部署”页：%[3]s
2. 在“免凭据拉取地址”里找到这个地址，点“授权”。
3. 输入上面的确认码，确认要提供的分支（用账号密码登录的，还要再输入一次密码）。

授权之后重新部署（重新拉取），就会拿到仓库的内容。确认码 24 小时内有效，过期后再拉取一次会生成新的。

---

# This pull address is not authorized yet

- Repository: %[1]s
- Confirmation code: **%[2]s**

This is a credential-free pull address of Gitrepo. Until an administrator approves it, it serves only this file.
To approve it, open the Deploy tab of %[1]s in the Gitrepo console (%[3]s), choose Authorize next to this
address and enter the confirmation code. Then deploy (pull) again.
`, slug, code, console)
}
