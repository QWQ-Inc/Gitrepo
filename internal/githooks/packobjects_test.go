package githooks

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

func TestRefHidden(t *testing.T) {
	hub := []string{"refs/backup", "refs/gitrepo"}
	// A pull address serving main only, without tags.
	pull := append(append([]string{}, hub...), "refs/heads", "!refs/heads/main", "HEAD", "refs/tags")
	for _, c := range []struct {
		patterns []string
		ref      string
		hidden   bool
	}{
		{hub, "refs/backup/1700000000/refs/heads/main", true},
		{hub, "refs/gitrepo/split/3/refs/heads/main", true},
		{hub, "refs/heads/main", false},
		{hub, "refs/backups", false}, // a prefix only up to a "/"
		{hub, "refs/backup", true},
		{hub, "HEAD", false},
		{pull, "refs/heads/main", false},
		{pull, "refs/heads/main2", true},
		{pull, "refs/heads/main/x", false},
		{pull, "refs/heads/dev", true},
		{pull, "refs/tags/v1", true},
		{pull, "HEAD", true},
		{pull, "refs/backup/1/refs/heads/main", true},
		{[]string{"refs/heads", "!^refs/heads/main"}, "refs/heads/main", false},
		{[]string{"!refs/heads/main", "refs/heads"}, "refs/heads/main", true}, // the last match wins
		{nil, "refs/heads/main", false},
	} {
		if got := RefHidden(c.patterns, c.ref); got != c.hidden {
			t.Errorf("RefHidden(%q, %s) = %v", c.patterns, c.ref, got)
		}
	}
}

func TestPackWants(t *testing.T) {
	a, b, c := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 64)
	got, err := packWants([]byte("--shallow " + b + "\n" + a + "\n" + c + "\n--not\n" + b + "\n\n"))
	if err != nil || strings.Join(got, ",") != a+","+c {
		t.Fatalf("wants %v, %v", got, err)
	}
	// A second --not makes what follows wanted again.
	if got, _ := packWants([]byte(a + "\n--not\n" + b + "\n--not\n" + c + "\n")); strings.Join(got, ",") != a+","+c {
		t.Fatalf("wants after --not --not: %v", got)
	}
	for _, in := range []string{"main\n", "^" + a + "\n", "--all\n", a + "^{tree}\n", strings.ToUpper(a) + "\n"} {
		if _, err := packWants([]byte(in)); err == nil {
			t.Errorf("accepted %q", in)
		}
	}
}

// hubRepo builds a repository with published history, backups, an
// internal ref and garbage, and returns the objects by name.
func hubRepo(t *testing.T) (string, map[string]string) {
	dir := t.TempDir()
	git(t, dir, "", "init", "-q", "--bare")
	o := map[string]string{}
	blob := func(name, content string) string {
		o[name] = git(t, dir, content, "hash-object", "-w", "--stdin")
		return o[name]
	}
	tree := func(name string, files ...string) string {
		var in strings.Builder
		for i := 0; i < len(files); i += 2 {
			in.WriteString("100644 blob " + o[files[i+1]] + "\t" + files[i] + "\n")
		}
		o[name] = git(t, dir, in.String(), "mktree")
		return o[name]
	}
	commit := func(name, tree, parent string) string {
		args := []string{"commit-tree", o[tree], "-m", name}
		if parent != "" {
			args = append(args, "-p", o[parent])
		}
		o[name] = git(t, dir, "", args...)
		return o[name]
	}
	tag := func(name, target, typ string) string {
		o[name] = git(t, dir, "object "+o[target]+"\ntype "+typ+"\ntag "+name+"\ntagger t <t@example.com> 0 +0000\n\n"+name+"\n", "mktag")
		return o[name]
	}
	blob("one", "1\n")
	blob("old", "old\n")
	blob("two", "2\n")
	blob("three", "3\n")
	blob("key", "AWS_SECRET=hunter2\n")
	tree("t1", "a.txt", "one", "old.txt", "old")
	tree("t2", "a.txt", "two")
	tree("t3", "a.txt", "three")
	tree("tSecret", "a.txt", "two", "secret.txt", "key")
	tree("tRevert", "a.txt", "two", "old.txt", "old")
	commit("c1", "t1", "")
	commit("c2", "t2", "c1")
	commit("c3", "t3", "c2")
	commit("secret", "tSecret", "c2")   // force-pushed away
	commit("amended", "t3", "c2")       // c3 before an amend: the same tree
	commit("revert", "tRevert", "c2")   // brings back a file of c1
	commit("dangling", "t3", "c3")      // no ref at all
	commit("internal", "tSecret", "c2") // an internal ref
	tag("v1", "c1", "commit")           // published
	tag("inner", "c1", "commit")        // reached only through "outer"
	tag("outer", "inner", "tag")        // published
	tag("deleted", "c2", "commit")      // a deleted tag, backed up
	for ref, obj := range map[string]string{
		"refs/heads/main":                      "c3",
		"refs/tags/v1":                         "v1",
		"refs/tags/nested":                     "outer",
		"refs/backup/1/refs/heads/main":        "secret",
		"refs/backup/2/refs/heads/main":        "amended",
		"refs/backup/3/refs/heads/main":        "revert",
		"refs/backup/4/refs/tags/old":          "deleted",
		"refs/gitrepo/split/1/refs/heads/main": "internal",
	} {
		git(t, dir, "", "update-ref", ref, o[obj])
	}
	git(t, dir, "", "symbolic-ref", "HEAD", "refs/heads/main")
	t.Setenv("GIT_DIR", dir)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "transfer.hideRefs")
	t.Setenv("GIT_CONFIG_VALUE_0", "refs/backup/")
	t.Setenv("GIT_CONFIG_KEY_1", "transfer.hideRefs")
	t.Setenv("GIT_CONFIG_VALUE_1", "refs/gitrepo")
	return dir, o
}

func TestHiddenWant(t *testing.T) {
	_, o := hubRepo(t)
	for _, c := range []struct {
		wants   []string
		refused string
	}{
		{[]string{"c3"}, ""},                 // a branch
		{[]string{"v1", "outer"}, ""},        // tags
		{[]string{"c1"}, ""},                 // published history, by ID
		{[]string{"inner"}, ""},              // a tag inside a published tag
		{[]string{"t1", "old", "one"}, ""},   // older published content (partial clones)
		{[]string{"t3", "three"}, ""},        // also in the backup of the amended commit
		{[]string{"secret"}, "secret"},       // a backup
		{[]string{"c3", "secret"}, "secret"}, // ... among published commits
		{[]string{"amended"}, "amended"},     // a backup sharing its tree with a branch
		{[]string{"revert"}, "revert"},
		{[]string{"deleted"}, "deleted"},   // a backed-up tag of a published commit
		{[]string{"internal"}, "internal"}, // an internal ref
		{[]string{"dangling"}, "dangling"}, // no ref
		{[]string{"key"}, "key"},           // content only a backup has
		{[]string{"tSecret"}, "tSecret"},
		{[]string{"old", "tRevert"}, "tRevert"},
	} {
		var wants []string
		for _, w := range c.wants {
			wants = append(wants, o[w])
		}
		got, err := hiddenWant(context.Background(), "git", wants)
		if err != nil {
			t.Fatalf("%v: %v", c.wants, err)
		}
		if got != o[c.refused] {
			t.Errorf("%v: refused %q, want %q (%s)", c.wants, got, c.refused, o[c.refused])
		}
	}
	missing := strings.Repeat("0", 40)
	if got, err := hiddenWant(context.Background(), "git", []string{missing}); got != missing || err != nil {
		t.Errorf("a missing object: %q, %v", got, err)
	}
}

func TestPackObjectsHook(t *testing.T) {
	_, o := hubRepo(t)
	run := func(input string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := PackObjects([]string{"git", "pack-objects", "--revs", "--stdout"}, strings.NewReader(input), &out, &errOut)
		return code, out.String(), errOut.String()
	}
	if code, out, errOut := run(o["c1"] + "\n--not\n\n"); code != 0 || !strings.HasPrefix(out, "PACK") {
		t.Fatalf("published commit: %d %.20q %s", code, out, errOut)
	}
	// Shallow fetches: a global option comes first.
	var out, errOut bytes.Buffer
	if code := PackObjects([]string{"git", "--shallow-file", "", "pack-objects", "--revs", "--stdout", "--shallow"},
		strings.NewReader("--shallow "+o["c2"]+"\n"+o["c3"]+"\n--not\n\n"), &out, &errOut); code != 0 || !strings.HasPrefix(out.String(), "PACK") {
		t.Fatalf("shallow: %d %.20q %s", code, out.String(), errOut.String())
	}
	if code, out, errOut := run(o["secret"] + "\n--not\n" + o["c2"] + "\n\n"); code != 1 || out != "" ||
		!strings.Contains(errOut, "gitrepo: refusing to send "+o["secret"]) {
		t.Fatalf("backup: %d %.20q %s", code, out, errOut)
	}
	if code, _, errOut := run("main\n"); code != 1 || !strings.Contains(errOut, "unexpected input") {
		t.Fatalf("a ref name: %d %s", code, errOut)
	}
	for _, args := range [][]string{{"sh", "-c", "true"}, {"git", "config", "x"}} {
		if code := PackObjects(args, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}); code != 1 {
			t.Fatalf("ran %q", args)
		}
	}
}
