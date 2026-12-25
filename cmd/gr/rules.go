package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/qwq-inc/gitrepo/internal/config"
	"github.com/qwq-inc/gitrepo/internal/pushrules"
)

type pushRule struct {
	Name    string          `json:"name"`
	Repos   []string        `json:"repos"`
	Rules   pushrules.Rules `json:"rules"`
	Summary []string        `json:"summary"`
	Enabled bool            `json:"enabled"`
}

// ruleFlags are the rule settings of add and set.
type ruleFlags struct {
	repos                                                []string
	message, messageDeny, branch, tag, email, files, max string
	signoff, secrets                                     bool
}

func (f *ruleFlags) register(c *cobra.Command) {
	c.Flags().StringArrayVar(&f.repos, "repos", nil, "repositories it applies to (repeatable patterns: acme/app, acme/*; default '*')")
	c.Flags().StringVar(&f.message, "message-regex", "", `every new commit message must match (merges exempt), e.g. '^(feat|fix|docs|chore)(\(.+\))?: .+'`)
	c.Flags().StringVar(&f.messageDeny, "message-deny-regex", "", `no new commit message may match, e.g. '(?i)\bwip\b'`)
	c.Flags().BoolVar(&f.signoff, "require-signoff", false, "commits need a Signed-off-by line (git commit -s)")
	c.Flags().StringVar(&f.branch, "branch-regex", "", `names of new branches must match, e.g. '^(main|develop|feature/.+|fix/.+)$'`)
	c.Flags().StringVar(&f.tag, "tag-regex", "", `names of new tags must match, e.g. '^v\d+\.\d+\.\d+$'`)
	c.Flags().StringVar(&f.email, "author-email-regex", "", `author and committer e-mails must match, e.g. '@example\.com$'`)
	c.Flags().StringVar(&f.files, "deny-files", "", `refuse added or changed paths matching, e.g. '\.(exe|dll|zip)$'`)
	c.Flags().BoolVar(&f.secrets, "prevent-secrets", false, "refuse private keys, credential files, .env and known tokens")
	c.Flags().StringVar(&f.max, "max-file-size", "", "refuse new files larger than this (e.g. 10MiB)")
}

// rules builds the rule set: from scratch, or on top of base (set).
func (f *ruleFlags) rules(c *cobra.Command, base pushrules.Rules) (pushrules.Rules, error) {
	r := base
	str := func(flag string, dst *string, v string) {
		if c.Flags().Changed(flag) {
			*dst = v
		}
	}
	str("message-regex", &r.MessageRegex, f.message)
	str("message-deny-regex", &r.MessageDenyRegex, f.messageDeny)
	str("branch-regex", &r.BranchRegex, f.branch)
	str("tag-regex", &r.TagRegex, f.tag)
	str("author-email-regex", &r.AuthorEmailRegex, f.email)
	str("deny-files", &r.FileDenyRegex, f.files)
	if c.Flags().Changed("require-signoff") {
		r.RequireSignoff = f.signoff
	}
	if c.Flags().Changed("prevent-secrets") {
		r.PreventSecrets = f.secrets
	}
	if c.Flags().Changed("max-file-size") {
		if f.max == "" || f.max == "0" {
			r.MaxFileSize = 0
		} else {
			n, err := config.ParseByteSize(f.max)
			if err != nil {
				return r, err
			}
			r.MaxFileSize = n
		}
	}
	return r, nil
}

func rulesCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rules",
		Short: "Push rules: commit messages, branch and tag names, author e-mails, forbidden files, secrets",
		Long: `Push rules are checked by the hub on every push (HTTPS and SSH): a push
that breaks one is refused with the reasons, so mirrors (GitHub, GitLab, ...)
only ever receive commits that comply - no paid plan needed on them.
Only commits and files new to the hub are checked: history accepted before a
rule existed stays as it is. Merge commits are exempt from message rules.

Developers can check the same rules before committing and pushing:
gr hooks install (in their clone).`,
	}
	var f ruleFlags
	add := &cobra.Command{
		Use:   "add NAME",
		Short: "Add a push rule set",
		Example: `  gr rules add conventional --repos 'acme/*' --message-regex '^(feat|fix|docs|style|refactor|perf|test|build|ci|chore|revert)(\(.+\))?!?: .+'
  gr rules add hygiene --prevent-secrets --deny-files '\.(exe|dll)$' --max-file-size 20MiB
  gr rules add company --author-email-regex '@example\.com$' --branch-regex '^(main|develop|feature/.+|fix/.+|release/.+)$'`,
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			rules, err := f.rules(c, pushrules.Rules{})
			if err != nil {
				return err
			}
			body := map[string]any{"name": args[0], "rules": rules}
			if len(f.repos) > 0 {
				body["repos"] = f.repos
			}
			var out pushRule
			if err := call(http.MethodPost, "/api/push-rules", body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			fmt.Printf("push rule %s for %s:\n  %s\n", out.Name, strings.Join(out.Repos, ", "), strings.Join(out.Summary, "\n  "))
			return nil
		},
	}
	f.register(add)

	var enable, disable bool
	set := &cobra.Command{
		Use: "set NAME", Short: "Change a push rule set (only the flags given; an empty value removes a rule)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			var cur pushRule
			if err := call(http.MethodGet, "/api/push-rules/"+url.PathEscape(args[0]), nil, &cur); err != nil {
				return err
			}
			rules, err := f.rules(c, cur.Rules)
			if err != nil {
				return err
			}
			body := map[string]any{"rules": rules}
			if len(f.repos) > 0 {
				body["repos"] = f.repos
			}
			if enable && disable {
				return errors.New("--enable and --disable are exclusive")
			}
			if enable || disable {
				body["enabled"] = enable
			}
			var out pushRule
			if err := call(http.MethodPatch, "/api/push-rules/"+url.PathEscape(args[0]), body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			fmt.Printf("push rule %s for %s (enabled %v):\n  %s\n", out.Name, strings.Join(out.Repos, ", "), out.Enabled, strings.Join(out.Summary, "\n  "))
			return nil
		},
	}
	f.register(set)
	set.Flags().BoolVar(&enable, "enable", false, "enforce the rule set again")
	set.Flags().BoolVar(&disable, "disable", false, "stop enforcing it (kept for later)")

	list := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "List push rule sets", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			var rs []pushRule
			if err := call(http.MethodGet, "/api/push-rules", nil, &rs); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(rs)
			}
			for _, r := range rs {
				state := ""
				if !r.Enabled {
					state = " (disabled)"
				}
				fmt.Printf("%s%s - %s\n  %s\n", r.Name, state, strings.Join(r.Repos, ", "), strings.Join(r.Summary, "\n  "))
			}
			return nil
		},
	}
	rm := &cobra.Command{
		Use: "rm NAME", Short: "Remove a push rule set", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := call(http.MethodDelete, "/api/push-rules/"+url.PathEscape(args[0]), nil, nil); err != nil {
				return err
			}
			fmt.Printf("push rule %s removed\n", args[0])
			return nil
		},
	}

	var prePush, commitMsg bool
	check := &cobra.Command{
		Use:   "check [REMOTE]",
		Short: "Check local commits against the hub's push rules (run by the hooks of gr hooks install)",
		Long: `Check local commits against the push rules of the hub repository behind a
remote (default: gitrepo.remote from gr hooks install, else hub, else origin).
Without flags it checks what "git push REMOTE HEAD" would send. The rules
are read from the hub (with the git credentials of the remote, or
GITREPO_TOKEN) and cached for ten minutes in .git/gitrepo/.`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			switch {
			case commitMsg:
				if len(args) != 1 {
					return errors.New("--commit-msg takes the message file")
				}
				return checkCommitMsg(args[0])
			case prePush:
				if len(args) < 1 {
					return errors.New("--pre-push takes the remote name (and URL) git passes")
				}
				return checkPrePush(args[0], os.Stdin)
			}
			remote := ""
			if len(args) > 0 {
				remote = args[0]
			}
			return checkHead(remote)
		},
	}
	check.Flags().BoolVar(&prePush, "pre-push", false, "run as a pre-push hook (reads git's ref lines on stdin)")
	check.Flags().BoolVar(&commitMsg, "commit-msg", false, "run as a commit-msg hook (checks the message file)")
	cmd.AddCommand(add, set, list, rm, check)
	return cmd
}

func hooksCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "hooks", Short: "Git hooks for this clone that check the hub's push rules before committing and pushing"}
	var remote string
	var force bool
	install := &cobra.Command{
		Use:   "install",
		Short: "Install pre-push and commit-msg hooks in this clone",
		Long: `Install pre-push and commit-msg hooks in this clone. They check the push
rules of the hub repository behind REMOTE before a commit is made and before a
push, so problems show up at once instead of as a refused push. The hub checks
the rules either way; "git push --no-verify" skips only the local check.`,
		Example: "  gr hooks install            # the remote named hub, else origin\n  gr hooks install --remote upstream",
		Args:    cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			if remote == "" {
				remote = defaultRemote()
			}
			if _, err := gitOut("remote", "get-url", remote); err != nil {
				return fmt.Errorf("no remote %q in this clone (use --remote)", remote)
			}
			dir, err := gitOut("rev-parse", "--git-path", "hooks")
			if err != nil {
				return fmt.Errorf("not in a git repository: %w", err)
			}
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			self, _ := os.Executable()
			hooks := map[string]string{
				"pre-push":   "rules check --pre-push \"$@\"",
				"commit-msg": "rules check --commit-msg \"$1\"",
			}
			for name, args := range hooks {
				p := filepath.Join(dir, name)
				if b, err := os.ReadFile(p); err == nil && !strings.Contains(string(b), hookMarker) && !force {
					return fmt.Errorf("%s exists and is not Gitrepo's; move it away or use --force", p)
				}
				script := fmt.Sprintf("#!/bin/sh\n%s\n# Remove this file to stop checking.\ngr=%s\n[ -x \"$gr\" ] || gr=gr\nexec \"$gr\" %s\n", hookMarker, shellQuote(self), args)
				if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
					return err
				}
			}
			if _, err := gitOut("config", "gitrepo.remote", remote); err != nil {
				return err
			}
			fmt.Printf("hooks installed in %s; commits and pushes to %s are checked against the hub's push rules\n", dir, remote)
			sets, base, err := remoteRules(remote, true)
			switch {
			case err != nil:
				fmt.Fprintf(os.Stderr, "note: cannot read the rules yet (%v)\n", err)
			case len(sets) == 0:
				fmt.Printf("%s has no push rules for this repository at the moment\n", base)
			default:
				for _, s := range sets {
					fmt.Printf("  %s: %s\n", s.Name, strings.Join(s.Rules.Describe(), "; "))
				}
			}
			return nil
		},
	}
	install.Flags().StringVar(&remote, "remote", "", "the remote that is the Gitrepo hub (default hub, else origin)")
	install.Flags().BoolVar(&force, "force", false, "replace existing hooks")
	cmd.AddCommand(install)
	return cmd
}

const hookMarker = "# Gitrepo push rules (gr hooks install)."

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func gitOut(args ...string) (string, error) {
	out, err := exec.Command("git", args...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return "", fmt.Errorf("%s", strings.TrimSpace(string(ee.Stderr)))
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func defaultRemote() string {
	if r, err := gitOut("config", "gitrepo.remote"); err == nil && r != "" {
		return r
	}
	if _, err := gitOut("remote", "get-url", "hub"); err == nil {
		return "hub"
	}
	return "origin"
}

// hubOf turns a remote URL into the hub's base URL and the repository.
func hubOf(remoteURL string) (base, slug string, err error) {
	var host, p, scheme string
	switch {
	case strings.Contains(remoteURL, "://"):
		u, err := url.Parse(remoteURL)
		if err != nil {
			return "", "", err
		}
		scheme, host, p = u.Scheme, u.Host, u.Path
		if scheme == "ssh" {
			scheme, host = "https", u.Hostname()
		}
	case regexp.MustCompile(`^[^/@]+@[^:/]+:`).MatchString(remoteURL): // git@host:org/name.git
		at := strings.Index(remoteURL, "@")
		colon := strings.Index(remoteURL, ":")
		scheme, host, p = "https", remoteURL[at+1:colon], "/"+remoteURL[colon+1:]
	default:
		return "", "", fmt.Errorf("cannot tell the hub from %q", remoteURL)
	}
	parts := strings.Split(strings.Trim(strings.TrimSuffix(strings.Trim(p, "/"), ".git"), "/"), "/")
	if len(parts) < 2 {
		return "", "", fmt.Errorf("cannot tell the repository from %q", remoteURL)
	}
	prefix := strings.Join(parts[:len(parts)-2], "/")
	base = scheme + "://" + host
	if prefix != "" {
		base += "/" + prefix
	}
	return base, parts[len(parts)-2] + "/" + parts[len(parts)-1], nil
}

type rulesCache struct {
	URL     string          `json:"url"`
	Fetched int64           `json:"fetched"`
	Sets    []pushrules.Set `json:"sets"`
}

// remoteRules returns the push rules of the hub repository behind remote,
// cached for ten minutes (fresh forces a read).
func remoteRules(remote string, fresh bool) ([]pushrules.Set, string, error) {
	remoteURL, err := gitOut("remote", "get-url", remote)
	if err != nil {
		return nil, "", fmt.Errorf("no remote %q", remote)
	}
	base, slug, err := hubOf(remoteURL)
	if err != nil {
		return nil, "", err
	}
	api := base + "/api/repos/" + slug + "/push-rules"
	cachePath := ""
	if dir, err := gitOut("rev-parse", "--git-path", "gitrepo"); err == nil {
		cachePath = filepath.Join(dir, "push-rules.json")
	}
	var cached rulesCache
	if cachePath != "" {
		if b, err := os.ReadFile(cachePath); err == nil && json.Unmarshal(b, &cached) == nil && cached.URL == api {
			if !fresh && time.Since(time.Unix(cached.Fetched, 0)) < 10*time.Minute {
				return cached.Sets, base, nil
			}
		} else {
			cached = rulesCache{}
		}
	}
	sets, err := fetchRules(api, remoteURL)
	if err != nil {
		if cached.URL == api {
			fmt.Fprintf(os.Stderr, "gr: cannot refresh the push rules (%v); using the copy from %s\n", err, time.Unix(cached.Fetched, 0).Format("2006-01-02 15:04"))
			return cached.Sets, base, nil
		}
		return nil, base, err
	}
	if cachePath != "" {
		os.MkdirAll(filepath.Dir(cachePath), 0o755)
		b, _ := json.Marshal(rulesCache{URL: api, Fetched: time.Now().Unix(), Sets: sets})
		os.WriteFile(cachePath, b, 0o600)
	}
	return sets, base, nil
}

func fetchRules(api, remoteURL string) ([]pushrules.Set, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, api, nil)
	if err != nil {
		return nil, err
	}
	// The remote's own git credentials (token or account password), else
	// GITREPO_TOKEN.
	if user, pass := gitCredential(api, remoteURL); pass != "" {
		req.SetBasicAuth(user, pass)
	} else if tok := os.Getenv("GITREPO_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", api, resp.Status)
	}
	var out struct {
		Sets []pushrules.Set `json:"sets"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("%s: %v", api, err)
	}
	return out.Sets, nil
}

// gitCredential asks git's credential helpers for the remote's credentials,
// without prompting.
func gitCredential(api, remoteURL string) (string, string) {
	u, err := url.Parse(api)
	if err != nil {
		return "", ""
	}
	if ru, err := url.Parse(remoteURL); err == nil && ru.User != nil {
		if pw, ok := ru.User.Password(); ok {
			return ru.User.Username(), pw
		}
	}
	cmd := exec.Command("git", "credential", "fill")
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_ASKPASS=", "SSH_ASKPASS=")
	cmd.Stdin = strings.NewReader("protocol=" + u.Scheme + "\nhost=" + u.Host + "\n\n")
	out, err := cmd.Output()
	if err != nil {
		return "", ""
	}
	var user, pass string
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "username="); ok {
			user = v
		}
		if v, ok := strings.CutPrefix(line, "password="); ok {
			pass = v
		}
	}
	return user, pass
}

func report(base string, problems []string, what, hint string) error {
	fmt.Fprintf(os.Stderr, "gr: this %s breaks the push rules of %s:\n", what, base)
	for _, p := range problems {
		fmt.Fprintf(os.Stderr, "  %s\n", p)
	}
	fmt.Fprintf(os.Stderr, "gr: %s\n", hint)
	return errors.New("push rules not met")
}

func checkCommitMsg(file string) error {
	remote := defaultRemote()
	sets, base, err := remoteRules(remote, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gr: not checking the commit message: %v (the hub checks it when you push)\n", err)
		return nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	problems, err := pushrules.CheckMessage(sets, cleanMessage(string(b)))
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return report(base, problems, "commit message", "your message is kept in "+file+" (git commit -e -F "+file+" to edit it)")
	}
	return nil
}

// cleanMessage drops comment lines and everything below git's scissors
// line, as git does before it stores the message.
func cleanMessage(s string) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, "# ------------------------ >8 ------------------------") {
			break
		}
		if strings.HasPrefix(l, "#") {
			continue
		}
		lines = append(lines, l)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

const zeroID = "0000000000000000000000000000000000000000"

// checkPrePush checks the refs git is about to push (the pre-push hook's
// stdin: "<local ref> <local sha> <remote ref> <remote sha>").
func checkPrePush(remote string, stdin io.Reader) error {
	if want := defaultRemote(); want != remote {
		return nil // only pushes to the hub are checked
	}
	var updates []pushrules.Update
	sc := bufio.NewScanner(stdin)
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) != 4 {
			continue
		}
		updates = append(updates, pushrules.Update{Ref: f[2], Old: f[3], New: f[1]})
	}
	return checkUpdates(remote, updates)
}

// checkHead checks what pushing HEAD to its branch on remote would send.
func checkHead(remote string) error {
	if remote == "" {
		remote = defaultRemote()
	}
	head, err := gitOut("rev-parse", "HEAD")
	if err != nil {
		return err
	}
	branch, err := gitOut("symbolic-ref", "--short", "HEAD")
	if err != nil {
		return errors.New("HEAD is not on a branch")
	}
	old := zeroID
	if sha, err := gitOut("rev-parse", "--verify", "-q", "refs/remotes/"+remote+"/"+branch); err == nil && sha != "" {
		old = sha
	}
	if err := checkUpdates(remote, []pushrules.Update{{Ref: "refs/heads/" + branch, Old: old, New: head}}); err != nil {
		return err
	}
	fmt.Printf("%s complies with the push rules of %s\n", branch, remote)
	return nil
}

func checkUpdates(remote string, updates []pushrules.Update) error {
	if len(updates) == 0 {
		return nil
	}
	sets, base, err := remoteRules(remote, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "gr: not checking the push rules: %v (the hub checks them)\n", err)
		return nil
	}
	if len(sets) == 0 {
		return nil
	}
	// What the remote has already: its tracking refs and the values it
	// reported (when this clone has those objects).
	exclude := []string{"--remotes=" + remote}
	for _, u := range updates {
		if strings.Trim(u.Old, "0") != "" {
			if _, err := gitOut("cat-file", "-e", u.Old+"^{commit}"); err == nil {
				exclude = append(exclude, u.Old)
			}
		}
	}
	problems, err := pushrules.Check(context.Background(), sets, pushrules.Push{Updates: updates, Exclude: exclude})
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return report(base, problems, "push", "fix the commits (git commit --amend, git rebase -i) and push again; git push --no-verify skips only this local check, the hub checks the same rules")
	}
	return nil
}
