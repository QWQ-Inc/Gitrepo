package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type pullURL struct {
	ID        int64    `json:"id"`
	Repo      string   `json:"repo"`
	Note      string   `json:"note"`
	Branches  []string `json:"branches"`
	Tags      bool     `json:"tags"`
	AllowedIP string   `json:"allowed_ip"`
	Enabled   bool     `json:"enabled"`
	State     string   `json:"state"`
	Code      string   `json:"code"`
	Requests  []struct {
		IP    string     `json:"ip"`
		Agent string     `json:"agent"`
		Last  *time.Time `json:"last"`
		Count int        `json:"count"`
	} `json:"requests"`
	LastUsedAt *time.Time `json:"last_used_at"`
	URL        string     `json:"url"`
}

func (p pullURL) serves() string {
	s := "all branches"
	if len(p.Branches) > 0 {
		s = strings.Join(p.Branches, ", ")
	}
	if p.Tags {
		s += " + tags"
	}
	return s
}

var pullStates = map[string]string{
	"waiting": "waiting for a first pull", "pending": "pulled; approve with its code", "active": "active", "disabled": "disabled",
}

func pullURLCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pull-url",
		Short: "Credential-free pull addresses for deploy platforms that can only clone a URL",
		Long: `A pull address lets a deploy platform clone a private repository from a
plain URL, without a token, password or SSH key. The URL itself is the secret:
keep it like a token.

It serves nothing of the repository until you approve it: point the platform
at the URL and deploy once; the platform receives a stand-in whose file
GITREPO-AUTHORIZE.md (and commit message) shows a confirmation code. Approve
the address with that code (gr pull-url approve, or the console), then deploy
again. Approved, it serves the chosen branches read-only; you can change them,
limit it to a network, disable or delete it at any time.`,
	}
	var branches []string
	var tags bool
	var note string
	create := &cobra.Command{
		Use:     "create ORG/NAME",
		Short:   "Create a pull address (shown once)",
		Example: "  gr pull-url create acme/web --branch main --note 'StackEnigma production'",
		Args:    cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			var out pullURL
			if err := call(http.MethodPost, "/api/repos/"+args[0]+"/pull-links", map[string]any{"note": note, "branches": branches, "tags": tags}, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			fmt.Printf("pull address %d for %s (%s); shown only now:\n\n  %s\n\n", out.ID, out.Repo, out.serves(), out.URL)
			fmt.Println("Give it to the deploy platform and deploy once. The platform receives a stand-in with a confirmation code")
			fmt.Printf("(in GITREPO-AUTHORIZE.md and the commit message); then: gr pull-url approve %d --code XXXX-XXXX\n", out.ID)
			return nil
		},
	}
	create.Flags().StringArrayVar(&branches, "branch", nil, "branch to serve (repeatable; default: all branches; can be changed when approving)")
	create.Flags().BoolVar(&tags, "tags", false, "serve tags too")
	create.Flags().StringVar(&note, "note", "", "what it is for")

	list := &cobra.Command{
		Use: "list [ORG/NAME]", Aliases: []string{"ls"}, Short: "List pull addresses", Args: cobra.MaximumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			path := "/api/pull-links"
			if len(args) == 1 {
				path = "/api/repos/" + args[0] + "/pull-links"
			}
			var ls []pullURL
			if err := call(http.MethodGet, path, nil, &ls); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(ls)
			}
			w := table()
			fmt.Fprintln(w, "ID\tREPO\tSTATE\tSERVES\tNETWORK\tLAST PULL\tNOTE")
			for _, p := range ls {
				network := p.AllowedIP
				if network == "" {
					network = "any"
				}
				last := "-"
				if p.LastUsedAt != nil {
					last = ago(p.LastUsedAt)
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", p.ID, p.Repo, pullStates[p.State], p.serves(), network, last, p.Note)
			}
			if err := w.Flush(); err != nil {
				return err
			}
			for _, p := range ls {
				if p.State != "pending" {
					continue
				}
				fmt.Printf("\n%d is waiting for approval; pulled by:\n", p.ID)
				for _, q := range p.Requests {
					fmt.Printf("  %s  %s  %d time(s), last %s\n", q.IP, q.Agent, q.Count, ago(q.Last))
				}
			}
			return nil
		},
	}

	var code, allowIP, pwEnv string
	var pwStdin bool
	var approveBranches []string
	var approveTags bool
	approve := &cobra.Command{
		Use:   "approve ID --code CODE",
		Short: "Approve a pull address with the confirmation code its pull received",
		Long: `Approve a pull address with the confirmation code its pull received (shown
in GITREPO-AUTHORIZE.md and the commit message the deploy platform got, in the
server log, and in gr pull-url list --json). Check who pulled it first
(gr pull-url list): only addresses whose pulls you recognize should be approved.
With an account's session as GITREPO_TOKEN, give the account's password
(--password-env or --password-stdin) to confirm; admin tokens need none.`,
		Example: "  gr pull-url approve 3 --code K7PQ-M2XD --branch main",
		Args:    cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if code == "" {
				return errors.New("--code is required")
			}
			body := map[string]any{"code": code, "allowed_ip": allowIP}
			if c.Flags().Changed("branch") {
				body["branches"] = approveBranches
			}
			if c.Flags().Changed("tags") {
				body["tags"] = approveTags
			}
			if pwEnv != "" || pwStdin {
				pw, err := readPassword(pwEnv, pwStdin)
				if err != nil {
					return err
				}
				body["password"] = pw
			}
			var out pullURL
			if err := call(http.MethodPost, "/api/pull-links/"+args[0]+"/approve", body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			fmt.Printf("pull address %d of %s approved: serves %s read-only", out.ID, out.Repo, out.serves())
			if out.AllowedIP != "" {
				fmt.Printf(", only to %s", out.AllowedIP)
			}
			fmt.Println(". Deploy again.")
			return nil
		},
	}
	approve.Flags().StringVar(&code, "code", "", "the confirmation code")
	approve.Flags().StringArrayVar(&approveBranches, "branch", nil, "branches to serve (repeatable; default: as created)")
	approve.Flags().BoolVar(&approveTags, "tags", false, "serve tags too")
	approve.Flags().StringVar(&allowIP, "allow-ip", "", "serve only this address or network (CIDR), e.g. the one that pulled")
	approve.Flags().StringVar(&pwEnv, "password-env", "", "read the account password from this environment variable")
	approve.Flags().BoolVar(&pwStdin, "password-stdin", false, "read the account password from stdin")

	var setBranches []string
	var setTags, enable, disable bool
	var setIP, setNote string
	set := &cobra.Command{
		Use: "set ID", Short: "Change what a pull address serves, its network, or turn it off and on", Args: cobra.ExactArgs(1),
		Example: "  gr pull-url set 3 --branch main --branch release\n  gr pull-url set 3 --allow-ip 203.0.113.0/24\n  gr pull-url set 3 --allow-ip ''   # any network\n  gr pull-url set 3 --disable",
		RunE: func(c *cobra.Command, args []string) error {
			body := map[string]any{}
			if c.Flags().Changed("branch") {
				body["branches"] = setBranches
			}
			if c.Flags().Changed("tags") {
				body["tags"] = setTags
			}
			if c.Flags().Changed("allow-ip") {
				body["allowed_ip"] = setIP
			}
			if c.Flags().Changed("note") {
				body["note"] = setNote
			}
			if enable && disable {
				return errors.New("--enable and --disable are exclusive")
			}
			if enable || disable {
				body["enabled"] = enable
			}
			if len(body) == 0 {
				return errors.New("nothing to change")
			}
			var out pullURL
			if err := call(http.MethodPatch, "/api/pull-links/"+args[0], body, &out); err != nil {
				return err
			}
			if flagJSON {
				return printJSON(out)
			}
			fmt.Printf("pull address %d of %s: %s, serves %s\n", out.ID, out.Repo, pullStates[out.State], out.serves())
			return nil
		},
	}
	set.Flags().StringArrayVar(&setBranches, "branch", nil, "branches to serve (repeatable; --branch '' for all)")
	set.Flags().BoolVar(&setTags, "tags", false, "serve tags too (--tags=false to stop)")
	set.Flags().StringVar(&setIP, "allow-ip", "", "serve only this address or network ('' for any)")
	set.Flags().StringVar(&setNote, "note", "", "what it is for")
	set.Flags().BoolVar(&enable, "enable", false, "turn it back on")
	set.Flags().BoolVar(&disable, "disable", false, "stop serving (kept for later)")

	rm := &cobra.Command{
		Use: "rm ID", Short: "Delete a pull address (the URL stops working)", Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := call(http.MethodDelete, "/api/pull-links/"+args[0], nil, nil); err != nil {
				return err
			}
			fmt.Printf("pull address %s deleted\n", args[0])
			return nil
		},
	}
	cmd.AddCommand(create, list, approve, set, rm)
	return cmd
}
