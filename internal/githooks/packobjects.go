package githooks

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
)

// ----------------------------------------------------------- pack-objects

// PackObjects is upload-pack's uploadpack.packObjectsHook: upload-pack runs
// it instead of `git pack-objects` for every clone and fetch, over HTTP and
// SSH alike. args is the command upload-pack would have run ("git
// pack-objects …", or "git --shallow-file ” pack-objects …" for shallow
// fetches); stdin lists the objects the client wants.
//
// transfer.hideRefs keeps backups (refs/backup/) and internal refs
// (refs/gitrepo/) out of the ref advertisement, but under protocol v2
// upload-pack sends any object a client names ("wants can be anything"),
// and uploadpack.allowAnySHA1InWant=false does not change that. So before
// anything is packed:
//   - a wanted commit or tag must be reachable from a ref the client can
//     see (one that is not hidden);
//   - a wanted tree or blob must not be one that only hidden refs reach.
//
// Readers keep protocol v2 and what depends on it: bundle-uri, partial
// clones, fetching any published commit by its ID.
func PackObjects(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "git" || !slices.Contains(args[1:], "pack-objects") {
		say(stderr, "unexpected pack-objects hook command %q", strings.Join(args, " "))
		return 1
	}
	input, err := io.ReadAll(stdin)
	if err != nil {
		say(stderr, "cannot read the objects to pack: %v", err)
		return 1
	}
	wants, err := packWants(input)
	if err != nil {
		say(stderr, "%v", err)
		return 1
	}
	bad, err := hiddenWant(context.Background(), gitBin(), wants)
	if err != nil {
		say(stderr, "cannot check the requested objects: %v", err)
		return 1
	}
	if bad != "" {
		say(stderr, "refusing to send %s: it is not on any branch or tag you can read (history kept in backups is not served)", bad)
		return 1
	}
	cmd := exec.Command(gitBin(), args[1:]...)
	cmd.Stdin = bytes.NewReader(input)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() > 0 {
			return ee.ExitCode()
		}
		say(stderr, "pack-objects: %v", err)
		return 1
	}
	return 0
}

// packWants returns the wanted objects from what upload-pack writes to
// pack-objects --revs: "--shallow <id>" lines, wanted IDs, "--not", the
// IDs the client has. Anything else is an error rather than something to
// skip, so a future format cannot slip a want past the check.
func packWants(input []byte) ([]string, error) {
	var wants []string
	interesting := true
	for _, line := range strings.Split(string(input), "\n") {
		switch {
		case line == "":
		case line == "--not":
			interesting = !interesting
		case strings.HasPrefix(line, "--shallow ") && isObjectID(strings.TrimPrefix(line, "--shallow ")):
		case isObjectID(line):
			if interesting {
				wants = append(wants, line)
			}
		default:
			return nil, fmt.Errorf("unexpected input from upload-pack: %q", line)
		}
	}
	return wants, nil
}

// hiddenWant returns a wanted object the client may not have, or "".
func hiddenWant(ctx context.Context, git string, wants []string) (string, error) {
	if len(wants) == 0 {
		return "", nil
	}
	patterns, err := hideRefPatterns(ctx, git)
	if err != nil {
		return "", err
	}
	refs, err := listRefs(ctx, git)
	if err != nil {
		return "", err
	}
	var visibleTips, hiddenTips []string
	visible := map[string]bool{}
	for _, r := range refs {
		if RefHidden(patterns, r.name) {
			hiddenTips = append(hiddenTips, r.oid)
		} else if !visible[r.oid] {
			visible[r.oid] = true
			visibleTips = append(visibleTips, r.oid)
		}
	}
	// Clones and ordinary fetches want only what was advertised.
	var rest []string
	for _, w := range wants {
		if !visible[w] {
			rest = append(rest, w)
		}
	}
	if len(rest) == 0 {
		return "", nil
	}
	types, err := objectTypes(ctx, git, rest)
	if err != nil {
		return "", err
	}
	var linked, contents []string
	for _, w := range rest {
		switch types[w] {
		case "commit", "tag":
			linked = append(linked, w)
		case "tree", "blob":
			contents = append(contents, w)
		default:
			return w, nil
		}
	}
	if bad, err := unreachable(ctx, git, linked, visibleTips); bad != "" || err != nil {
		return bad, err
	}
	return hiddenOnly(ctx, git, contents, hiddenTips, visibleTips)
}

// unreachable returns one of the commits and tags in wants (or an object
// they lead to) that no visible ref reaches. A tag is reachable only
// through a ref or a chain of tags, which rev-list follows exactly.
func unreachable(ctx context.Context, git string, wants, visibleTips []string) (string, error) {
	if len(wants) == 0 {
		return "", nil
	}
	var in strings.Builder
	for _, w := range wants {
		in.WriteString(w + "\n")
	}
	for _, t := range visibleTips {
		in.WriteString("^" + t + "\n")
	}
	var bad string
	err := scanObjects(ctx, git, nil, in.String(), func(oid string) bool {
		bad = oid
		return true
	})
	return bad, err
}

// hiddenOnly returns a tree or blob in wants that only hidden refs reach,
// or "". Objects no ref reaches at all (garbage awaiting gc) are not
// looked for: that would mean walking every object for each lazy fetch of
// a partial clone.
func hiddenOnly(ctx context.Context, git string, wants, hiddenTips, visibleTips []string) (string, error) {
	if len(wants) == 0 || len(hiddenTips) == 0 {
		return "", nil
	}
	// What the hidden refs add to the visible ones. This is a superset:
	// rev-list leaves out only what the trees of the commits where the two
	// histories meet contain, so content that the hidden history shares
	// with older visible commits is listed too.
	pending := map[string]bool{}
	for _, w := range wants {
		pending[w] = true
	}
	suspects := map[string]bool{}
	var in strings.Builder
	for _, t := range hiddenTips {
		in.WriteString(t + "\n")
	}
	for _, t := range visibleTips {
		in.WriteString("^" + t + "\n")
	}
	if err := scanObjects(ctx, git, nil, in.String(), func(oid string) bool {
		if pending[oid] {
			delete(pending, oid)
			suspects[oid] = true
		}
		return len(pending) == 0
	}); err != nil {
		return "", err
	}
	if len(suspects) == 0 {
		return "", nil
	}
	// Confirm with the visible history itself, newest first, stopping as
	// soon as every suspect has been found there.
	in.Reset()
	for _, t := range visibleTips {
		in.WriteString(t + "\n")
	}
	if err := scanObjects(ctx, git, []string{"--in-commit-order"}, in.String(), func(oid string) bool {
		delete(suspects, oid)
		return len(suspects) == 0
	}); err != nil {
		return "", err
	}
	for _, w := range wants {
		if suspects[w] {
			return w, nil
		}
	}
	return "", nil
}

// scanObjects runs `git rev-list --objects --no-object-names --stdin` and
// calls found with each object ID it lists until found returns true.
func scanObjects(ctx context.Context, git string, extra []string, input string, found func(oid string) bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := append([]string{"rev-list", "--objects", "--no-object-names"}, extra...)
	cmd := exec.CommandContext(ctx, git, append(args, "--stdin")...)
	cmd.Stdin = strings.NewReader(input)
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		if found(sc.Text()) {
			cancel()
			cmd.Wait()
			return nil
		}
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("git rev-list: %v: %s", err, strings.TrimSpace(errOut.String()))
	}
	return sc.Err()
}

type namedRef struct{ name, oid string }

// listRefs returns every ref and HEAD (when it resolves).
func listRefs(ctx context.Context, git string) ([]namedRef, error) {
	out, err := gitOutput(ctx, git, "", "for-each-ref", "--format=%(objectname) %(refname)")
	if err != nil {
		return nil, err
	}
	var refs []namedRef
	for _, l := range strings.Split(out, "\n") {
		if oid, name, ok := strings.Cut(l, " "); ok {
			refs = append(refs, namedRef{name: name, oid: oid})
		}
	}
	if head, err := gitOutput(ctx, git, "", "rev-parse", "-q", "--verify", "HEAD"); err == nil && isObjectID(strings.TrimSpace(head)) {
		refs = append(refs, namedRef{name: "HEAD", oid: strings.TrimSpace(head)})
	}
	return refs, nil
}

// objectTypes returns the type of each object ("missing" when absent).
func objectTypes(ctx context.Context, git string, oids []string) (map[string]string, error) {
	out, err := gitOutput(ctx, git, strings.Join(oids, "\n")+"\n", "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	types := map[string]string{}
	for _, l := range strings.Split(out, "\n") {
		if oid, typ, ok := strings.Cut(l, " "); ok {
			types[oid] = typ
		}
	}
	return types, nil
}

// hideRefPatterns returns upload-pack's hidden ref patterns
// (transfer.hideRefs and uploadpack.hideRefs, in configuration order),
// as git reads them: trailing slashes removed.
func hideRefPatterns(ctx context.Context, git string) ([]string, error) {
	cmd := exec.CommandContext(ctx, git, "config", "-z", "--get-regexp", `^(transfer|uploadpack)\.hiderefs$`)
	out, err := cmd.Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 && len(out) == 0 {
		return nil, nil // none set
	}
	if err != nil {
		return nil, fmt.Errorf("git config: %w", err)
	}
	var patterns []string
	for _, entry := range strings.Split(string(out), "\x00") {
		if _, value, ok := strings.Cut(entry, "\n"); ok {
			patterns = append(patterns, strings.TrimRight(value, "/"))
		}
	}
	return patterns, nil
}

// RefHidden reports whether hideRefs patterns hide ref, the way git's
// ref_is_hidden decides it (no namespaces): the last pattern that is ref
// or a prefix of it ending at a "/" wins; "!" negates; "^" (full name) is
// the same as without it.
func RefHidden(patterns []string, ref string) bool {
	for i := len(patterns) - 1; i >= 0; i-- {
		m, neg := strings.CutPrefix(patterns[i], "!")
		m = strings.TrimPrefix(m, "^")
		if rest, ok := strings.CutPrefix(ref, m); ok && (rest == "" || rest[0] == '/') {
			return !neg
		}
	}
	return false
}

func gitOutput(ctx context.Context, git, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, git, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errOut.String()))
	}
	return string(out), nil
}
