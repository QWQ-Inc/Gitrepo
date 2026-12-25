// Package pushrules checks a push against push rules: commit messages,
// branch and tag names, author e-mail addresses, forbidden files, secrets
// and file sizes. The hub runs it in its pre-receive hook (authoritative:
// mirrors only receive what the hub accepted); `gr hooks install` runs the
// same checks in a developer's clone before a commit or a push.
package pushrules

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// Rules is one rule set. Regular expressions use Go (RE2) syntax.
type Rules struct {
	// MessageRegex: every new commit's message must match (merge commits
	// are exempt: their messages are written by git).
	MessageRegex string `json:"message_regex,omitempty"`
	// MessageDenyRegex: no new commit's message may match.
	MessageDenyRegex string `json:"message_deny_regex,omitempty"`
	// RequireSignoff: every new non-merge commit carries a
	// "Signed-off-by:" line (Developer Certificate of Origin).
	RequireSignoff bool `json:"require_signoff,omitempty"`
	// BranchRegex / TagRegex: names of newly created branches / tags
	// (without refs/heads/, refs/tags/) must match.
	BranchRegex string `json:"branch_regex,omitempty"`
	TagRegex    string `json:"tag_regex,omitempty"`
	// AuthorEmailRegex: author and committer addresses of new commits must
	// match (e.g. "@example\\.com$").
	AuthorEmailRegex string `json:"author_email_regex,omitempty"`
	// FileDenyRegex: paths added or changed by new commits must not match.
	FileDenyRegex string `json:"file_deny_regex,omitempty"`
	// PreventSecrets refuses well-known secret files (private keys,
	// credential files, .env) and file contents that hold private keys or
	// well-known tokens.
	PreventSecrets bool `json:"prevent_secrets,omitempty"`
	// MaxFileSize refuses new files larger than this many bytes (0: none).
	MaxFileSize int64 `json:"max_file_size,omitempty"`
}

// Set is a named rule set, as handed to the hook and to clients.
type Set struct {
	Name  string `json:"name"`
	Rules Rules  `json:"rules"`
}

// Empty reports whether the rules check nothing.
func (r Rules) Empty() bool { return r == Rules{} }

// Validate checks the regular expressions and values.
func (r Rules) Validate() error {
	for name, re := range map[string]string{
		"message_regex": r.MessageRegex, "message_deny_regex": r.MessageDenyRegex, "branch_regex": r.BranchRegex,
		"tag_regex": r.TagRegex, "author_email_regex": r.AuthorEmailRegex, "file_deny_regex": r.FileDenyRegex,
	} {
		if re == "" {
			continue
		}
		if len(re) > 1000 {
			return fmt.Errorf("%s is too long", name)
		}
		if _, err := regexp.Compile(re); err != nil {
			return fmt.Errorf("%s: %v", name, err)
		}
	}
	if r.MaxFileSize < 0 {
		return errors.New("max_file_size must not be negative")
	}
	if r.Empty() {
		return errors.New("the rule set checks nothing; set at least one rule")
	}
	return nil
}

// Describe lists the rules in words (English, for the CLI and logs).
func (r Rules) Describe() []string {
	var out []string
	add := func(cond bool, s string) {
		if cond {
			out = append(out, s)
		}
	}
	add(r.MessageRegex != "", "commit messages match "+r.MessageRegex)
	add(r.MessageDenyRegex != "", "commit messages do not match "+r.MessageDenyRegex)
	add(r.RequireSignoff, "commits are signed off (Signed-off-by)")
	add(r.BranchRegex != "", "new branch names match "+r.BranchRegex)
	add(r.TagRegex != "", "new tag names match "+r.TagRegex)
	add(r.AuthorEmailRegex != "", "author and committer e-mails match "+r.AuthorEmailRegex)
	add(r.FileDenyRegex != "", "no files matching "+r.FileDenyRegex)
	add(r.PreventSecrets, "no secrets (private keys, credential files, tokens)")
	add(r.MaxFileSize > 0, "files at most "+strconv.FormatInt(r.MaxFileSize, 10)+" bytes")
	return out
}

type compiled struct {
	name                                       string
	r                                          Rules
	msg, msgDeny, branch, tag, email, fileDeny *regexp.Regexp
}

func compile(sets []Set) ([]compiled, error) {
	var out []compiled
	for _, s := range sets {
		c := compiled{name: s.Name, r: s.Rules}
		var err error
		re := func(src string) *regexp.Regexp {
			if src == "" || err != nil {
				return nil
			}
			var x *regexp.Regexp
			x, err = regexp.Compile(src)
			return x
		}
		c.msg, c.msgDeny, c.branch, c.tag = re(s.Rules.MessageRegex), re(s.Rules.MessageDenyRegex), re(s.Rules.BranchRegex), re(s.Rules.TagRegex)
		c.email, c.fileDeny = re(s.Rules.AuthorEmailRegex), re(s.Rules.FileDenyRegex)
		if err != nil {
			return nil, fmt.Errorf("push rule %s: %v", s.Name, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// Update is one ref update of a push (zero object IDs: created/deleted).
type Update struct {
	Ref, Old, New string
}

func isZero(id string) bool { return strings.Trim(id, "0") == "" }

// Push is what is checked.
type Push struct {
	// Git is the git binary; Dir the repository (empty: the current
	// directory or $GIT_DIR, as in a hook).
	Git, Dir string
	// Env is added to git's environment.
	Env     []string
	Updates []Update
	// Exclude are rev-list arguments for what the receiving side has
	// already: "--branches", "--tags" on the hub; "--remotes=origin" and
	// "^<sha>" in a clone.
	Exclude []string
	// Limit caps the number of problems reported (default 20).
	Limit int
}

// Commit is a new commit.
type Commit struct {
	ID, AuthorEmail, CommitterEmail, Message string
	Parents                                  int
}

// Check runs the rule sets against a push and returns the problems, one
// line each ("" when the push complies).
func Check(ctx context.Context, sets []Set, p Push) ([]string, error) {
	cs, err := compile(sets)
	if err != nil || len(cs) == 0 {
		return nil, err
	}
	limit := p.Limit
	if limit <= 0 {
		limit = 20
	}
	var problems []string
	more := 0
	report := func(format string, args ...any) {
		if len(problems) < limit {
			problems = append(problems, fmt.Sprintf(format, args...))
		} else {
			more++
		}
	}
	// Names of new branches and tags.
	var tips []string
	for _, u := range p.Updates {
		if isZero(u.New) {
			continue
		}
		tips = append(tips, u.New)
		if !isZero(u.Old) {
			continue
		}
		for _, c := range cs {
			if name, ok := strings.CutPrefix(u.Ref, "refs/heads/"); ok && c.branch != nil && !c.branch.MatchString(name) {
				report("branch %s: the name does not match %s (rule %s)", name, c.r.BranchRegex, c.name)
			}
			if name, ok := strings.CutPrefix(u.Ref, "refs/tags/"); ok && c.tag != nil && !c.tag.MatchString(name) {
				report("tag %s: the name does not match %s (rule %s)", name, c.r.TagRegex, c.name)
			}
		}
	}
	if len(tips) == 0 {
		return finish(problems, more), nil
	}
	var needCommits, needPaths, needBlobs bool
	for _, c := range cs {
		needCommits = needCommits || c.msg != nil || c.msgDeny != nil || c.email != nil || c.r.RequireSignoff
		needPaths = needPaths || c.fileDeny != nil || c.r.PreventSecrets
		needBlobs = needBlobs || c.r.PreventSecrets || c.r.MaxFileSize > 0
	}
	g := gitRunner{bin: p.Git, dir: p.Dir, env: p.Env}
	if g.bin == "" {
		g.bin = "git"
	}
	if needCommits {
		commits, err := g.commits(ctx, tips, p.Exclude)
		if err != nil {
			return nil, err
		}
		for _, cm := range commits {
			checkCommit(cs, cm, report)
		}
	}
	if needPaths {
		paths, err := g.changedPaths(ctx, tips, p.Exclude)
		if err != nil {
			return nil, err
		}
		for _, f := range paths {
			for _, c := range cs {
				if c.fileDeny != nil && c.fileDeny.MatchString(f.path) {
					report("commit %.10s: %s matches the forbidden files %s (rule %s)", f.commit, f.path, c.r.FileDenyRegex, c.name)
				}
				if c.r.PreventSecrets && SecretFile(f.path) {
					report("commit %.10s: %s looks like a secret (key or credential file) (rule %s)", f.commit, f.path, c.name)
				}
			}
		}
	}
	if needBlobs {
		if err := g.blobs(ctx, tips, p.Exclude, cs, report); err != nil {
			return nil, err
		}
	}
	return finish(problems, more), nil
}

func finish(problems []string, more int) []string {
	if more > 0 {
		problems = append(problems, fmt.Sprintf("… and %d more", more))
	}
	return problems
}

// checkCommit applies the commit rules to one commit.
func checkCommit(cs []compiled, cm Commit, report func(string, ...any)) {
	subject := cm.Message
	if i := strings.IndexByte(subject, '\n'); i >= 0 {
		subject = subject[:i]
	}
	if len(subject) > 60 {
		subject = subject[:60] + "…"
	}
	merge := cm.Parents > 1
	for _, c := range cs {
		if !merge && c.msg != nil && !c.msg.MatchString(cm.Message) {
			report("commit %.10s %q: the message does not match %s (rule %s)", cm.ID, subject, c.r.MessageRegex, c.name)
		}
		if c.msgDeny != nil && c.msgDeny.MatchString(cm.Message) {
			report("commit %.10s %q: the message matches the forbidden %s (rule %s)", cm.ID, subject, c.r.MessageDenyRegex, c.name)
		}
		if !merge && c.r.RequireSignoff && !signedOff(cm.Message) {
			report("commit %.10s %q: no Signed-off-by line (commit with -s) (rule %s)", cm.ID, subject, c.name)
		}
		if c.email != nil {
			if !c.email.MatchString(cm.AuthorEmail) {
				report("commit %.10s: author %s does not match %s (rule %s)", cm.ID, cm.AuthorEmail, c.r.AuthorEmailRegex, c.name)
			}
			if cm.CommitterEmail != cm.AuthorEmail && !c.email.MatchString(cm.CommitterEmail) {
				report("commit %.10s: committer %s does not match %s (rule %s)", cm.ID, cm.CommitterEmail, c.r.AuthorEmailRegex, c.name)
			}
		}
	}
}

// CheckMessage applies the message rules to a message being committed
// (the commit-msg hook). It returns the problems.
func CheckMessage(sets []Set, message string) ([]string, error) {
	cs, err := compile(sets)
	if err != nil {
		return nil, err
	}
	var problems []string
	report := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	for _, c := range cs {
		if c.msg != nil && !c.msg.MatchString(message) {
			report("the message does not match %s (rule %s)", c.r.MessageRegex, c.name)
		}
		if c.msgDeny != nil && c.msgDeny.MatchString(message) {
			report("the message matches the forbidden %s (rule %s)", c.r.MessageDenyRegex, c.name)
		}
		if c.r.RequireSignoff && !signedOff(message) {
			report("no Signed-off-by line (commit with -s) (rule %s)", c.name)
		}
	}
	return problems, nil
}

var signoffRE = regexp.MustCompile(`(?m)^Signed-off-by: .+<[^>]+>\s*$`)

func signedOff(msg string) bool { return signoffRE.MatchString(msg) }

// ------------------------------------------------------------------ secrets

var (
	secretNames = map[string]bool{
		"id_rsa": true, "id_dsa": true, "id_ecdsa": true, "id_ed25519": true, "id_ecdsa_sk": true, "id_ed25519_sk": true,
		".netrc": true, "_netrc": true, ".git-credentials": true, ".pgpass": true, ".htpasswd": true,
		"credentials.json": true, "service-account.json": true, "secring.gpg": true,
	}
	secretSuffixes = []string{".p12", ".pfx", ".key", ".keystore", ".jks", ".kdbx", ".ppk", ".gpg-key"}
	envExampleRE   = regexp.MustCompile(`(?i)\.(example|sample|template|dist|defaults?)$`)
	// Content that is a secret wherever it appears.
	secretContent = []*regexp.Regexp{
		regexp.MustCompile(`-----BEGIN ((RSA|DSA|EC|OPENSSH|ENCRYPTED|PGP) )?PRIVATE KEY( BLOCK)?-----`),
		regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),             // AWS access key
		regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36}\b`),    // GitHub tokens
		regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{60,}\b`), // GitHub fine-grained tokens
		regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20}\b`),      // GitLab tokens
		regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`), // Slack tokens
		regexp.MustCompile(`\bgr[ps]_[0-9a-f]{48,64}\b`),       // Gitrepo tokens and sessions
		regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}\b`),    // Anthropic keys
	}
	secretContentNames = []string{"private key", "AWS access key", "GitHub token", "GitHub token", "GitLab token", "Slack token", "Gitrepo token", "Anthropic key"}
)

// SecretFile reports whether a path names a well-known secret file.
func SecretFile(p string) bool {
	base := path.Base(p)
	lower := strings.ToLower(base)
	if secretNames[lower] || strings.HasSuffix(p, ".aws/credentials") || strings.HasSuffix(p, ".docker/config.json") {
		return true
	}
	if lower == ".env" || (strings.HasPrefix(lower, ".env.") && !envExampleRE.MatchString(lower)) {
		return true
	}
	for _, s := range secretSuffixes {
		if strings.HasSuffix(lower, s) {
			return true
		}
	}
	return false
}

// SecretIn returns what kind of secret content b holds ("" for none).
func SecretIn(b []byte) string {
	for i, re := range secretContent {
		if re.Match(b) {
			return secretContentNames[i]
		}
	}
	return ""
}

// ---------------------------------------------------------------------- git

type gitRunner struct {
	bin, dir string
	env      []string
}

func (g gitRunner) cmd(ctx context.Context, args ...string) *exec.Cmd {
	c := exec.CommandContext(ctx, g.bin, append([]string{"-c", "core.quotePath=false", "-c", "log.showSignature=false"}, args...)...)
	c.Dir = g.dir
	if len(g.env) > 0 {
		c.Env = append(c.Environ(), g.env...)
	}
	return c
}

func (g gitRunner) output(ctx context.Context, args ...string) ([]byte, error) {
	c := g.cmd(ctx, args...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

func revArgs(tips, exclude []string) []string {
	args := append([]string{}, tips...)
	if len(exclude) > 0 {
		args = append(args, "--not")
		args = append(args, exclude...)
	}
	return args
}

// commits lists the new commits.
func (g gitRunner) commits(ctx context.Context, tips, exclude []string) ([]Commit, error) {
	out, err := g.output(ctx, append([]string{"log", "-z", "--no-color", "--no-decorate", "--format=%x1e%H%x00%P%x00%ae%x00%ce%x00%B"}, revArgs(tips, exclude)...)...)
	if err != nil {
		return nil, err
	}
	var cs []Commit
	for _, rec := range strings.Split(string(out), "\x1e") {
		f := strings.SplitN(rec, "\x00", 6)
		if len(f) < 5 {
			continue
		}
		cs = append(cs, Commit{ID: f[0], Parents: len(strings.Fields(f[1])), AuthorEmail: f[2], CommitterEmail: f[3],
			Message: strings.TrimRight(f[4], "\n")})
	}
	return cs, nil
}

type changedPath struct{ commit, path string }

// changedPaths lists the paths added or changed by the new commits.
func (g gitRunner) changedPaths(ctx context.Context, tips, exclude []string) ([]changedPath, error) {
	out, err := g.output(ctx, append([]string{"log", "-z", "--no-color", "--no-renames", "--diff-filter=AMCT", "--name-only", "--format=%x1e%H"}, revArgs(tips, exclude)...)...)
	if err != nil {
		return nil, err
	}
	var paths []changedPath
	seen := map[string]bool{}
	for _, rec := range strings.Split(string(out), "\x1e") {
		f := strings.Split(rec, "\x00")
		if len(f) == 0 || f[0] == "" {
			continue
		}
		commit := strings.TrimSpace(f[0])
		for _, p := range f[1:] {
			p = strings.TrimPrefix(p, "\n")
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			paths = append(paths, changedPath{commit: commit, path: p})
		}
	}
	return paths, nil
}

// maxScan is the largest blob whose content is searched for secrets.
const maxScan = 1 << 20

// blobs checks the sizes and contents of the new blobs.
func (g gitRunner) blobs(ctx context.Context, tips, exclude []string, cs []compiled, report func(string, ...any)) error {
	var secrets bool
	var maxSize int64
	var maxName string
	for _, c := range cs {
		secrets = secrets || c.r.PreventSecrets
		if c.r.MaxFileSize > 0 && (maxSize == 0 || c.r.MaxFileSize < maxSize) {
			maxSize, maxName = c.r.MaxFileSize, c.name
		}
	}
	list, err := g.output(ctx, append([]string{"rev-list", "--objects"}, revArgs(tips, exclude)...)...)
	if err != nil {
		return err
	}
	type obj struct{ id, path string }
	var objs []obj
	for _, line := range strings.Split(string(list), "\n") {
		id, p, _ := strings.Cut(line, " ")
		if id != "" {
			objs = append(objs, obj{id, p})
		}
	}
	if len(objs) == 0 {
		return nil
	}
	c := g.cmd(ctx, "cat-file", "--batch")
	in, err := c.StdinPipe()
	if err != nil {
		return err
	}
	outPipe, err := c.StdoutPipe()
	if err != nil {
		return err
	}
	if err := c.Start(); err != nil {
		return err
	}
	defer func() { in.Close(); c.Process.Kill(); c.Wait() }()
	// Requests go out from a goroutine: the answers must be read while
	// git writes them, or both sides block on full pipes.
	go func() {
		w := bufio.NewWriter(in)
		for _, o := range objs {
			fmt.Fprintln(w, o.id)
		}
		w.Flush()
		in.Close()
	}()
	r := bufio.NewReaderSize(outPipe, 64<<10)
	for _, o := range objs {
		header, err := r.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read objects: %w", err)
		}
		f := strings.Fields(header)
		if len(f) < 3 {
			return fmt.Errorf("read objects: unexpected %q", strings.TrimSpace(header))
		}
		size, _ := strconv.ParseInt(f[2], 10, 64)
		var body []byte
		if f[1] == "blob" && secrets && size <= maxScan {
			body = make([]byte, size)
			if _, err := io.ReadFull(r, body); err != nil {
				return err
			}
		} else if _, err := io.CopyN(io.Discard, r, size); err != nil {
			return err
		}
		r.ReadByte() // the newline after the content
		if f[1] != "blob" {
			continue
		}
		name := o.path
		if name == "" {
			name = o.id[:min(len(o.id), 12)]
		}
		if maxSize > 0 && size > maxSize {
			report("%s is %d bytes, more than %d (rule %s)", name, size, maxSize, maxName)
		}
		if body != nil {
			if kind := SecretIn(body); kind != "" {
				for _, c := range cs {
					if c.r.PreventSecrets {
						report("%s contains a %s (rule %s)", name, kind, c.name)
						break
					}
				}
			}
		}
	}
	return nil
}
