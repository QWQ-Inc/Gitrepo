package server_test

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/qwq-inc/gitrepo/internal/client"
	"github.com/qwq-inc/gitrepo/internal/config"
)

// Backups are hidden refs. Hiding keeps them out of clones and ls-remote,
// but under protocol v2 upload-pack sends any object a client names by its
// ID. The pack-objects hook refuses what only hidden refs reach, over HTTPS
// and SSH, to readers and writers alike; published history stays
// fetchable by ID, so partial clones and fetches of a given commit work.
func TestBackupsAreNotFetchableByID(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.SSH.Listen = "127.0.0.1:0" })
	var dev, reader client.Token
	e.do(http.MethodPost, "/api/tokens", map[string]any{"name": "dev", "scopes": []string{"create"}}, &dev)
	e.do(http.MethodPost, "/api/tokens", map[string]any{"name": "reader", "scopes": []string{"read"}}, &reader)
	hub := e.hubURL(dev.Token, "acme/leak")
	work := filepath.Join(t.TempDir(), "work")
	e.run("", "init", "-q", "-b", "main", work)
	first := e.commit(work, "app.txt", "v1\n")
	oldBlob := strings.TrimSpace(e.run(work, "rev-parse", first+":app.txt"))
	e.commit(work, "app.txt", "v2\n")
	e.run(work, "push", "-q", hub, "main")
	secret := e.commit(work, "secret.txt", "AWS_SECRET=hunter2\n")
	secretBlob := strings.TrimSpace(e.run(work, "rev-parse", "HEAD:secret.txt"))
	secretTree := strings.TrimSpace(e.run(work, "rev-parse", "HEAD^{tree}"))
	e.run(work, "push", "-q", hub, "main")
	e.run(work, "reset", "-q", "--hard", "HEAD~1")
	e.run(work, "push", "-q", "--force", hub, "main")
	backups, err := e.git.ForEachRef(t.Context(), e.hubRepo("acme/leak"), "refs/backup/")
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 1 {
		t.Fatalf("backups: %v", backups)
	}
	for _, sha := range backups {
		if sha != secret {
			t.Fatalf("backup of %s, want %s", sha, secret)
		}
	}

	fetchWith := func(env []string, url, version, sha string) (string, error) {
		probe := filepath.Join(t.TempDir(), "probe")
		e.run("", "init", "-q", probe)
		cmd := exec.Command("git", "-c", "protocol.version="+version, "fetch", "-q", url, sha)
		cmd.Dir = probe
		cmd.Env = append(append(os.Environ(), clientEnv()...), env...)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	t.Run("https", func(t *testing.T) {
		for _, tok := range []string{reader.Token, dev.Token} {
			url := e.hubURL(tok, "acme/leak")
			if out, err := fetchWith(nil, url, "2", secret); err == nil {
				t.Fatalf("a backed-up commit was fetched by its ID (protocol v2):\n%s", out)
			} else {
				mustContain(t, out, "gitrepo: refusing to send "+secret)
			}
			if out, err := fetchWith(nil, url, "0", secret); err == nil {
				t.Fatalf("a backed-up commit was fetched by its ID (protocol v0):\n%s", out)
			}
		}
		if out, err := fetchWith(nil, e.hubURL(reader.Token, "acme/leak"), "2", first); err != nil {
			t.Fatalf("a published commit by its ID: %v\n%s", err, out)
		}
		shallow := filepath.Join(t.TempDir(), "shallow")
		e.run("", "-c", "protocol.version=2", "clone", "-q", "--depth", "1", e.hubURL(reader.Token, "acme/leak"), shallow)
		e.run(shallow, "-c", "protocol.version=2", "fetch", "-q", "--unshallow")
		if got := strings.TrimSpace(e.run(shallow, "rev-list", "--count", "HEAD")); got != "2" {
			t.Fatalf("unshallowed history: %s commits", got)
		}
	})

	t.Run("partial clone", func(t *testing.T) {
		clone := filepath.Join(t.TempDir(), "clone")
		e.run("", "-c", "protocol.version=2", "clone", "-q", "--filter=blob:none", e.hubURL(reader.Token, "acme/leak"), clone)
		// Missing objects are fetched by ID when needed.
		e.run(clone, "checkout", "-q", first)
		if got := e.run(clone, "cat-file", "-p", oldBlob); got != "v1\n" {
			t.Fatalf("old content: %q", got)
		}
		for _, obj := range []string{secretBlob, secretTree, secret} {
			if out, err := gitCmd(clone, "cat-file", "-p", obj); err == nil {
				t.Fatalf("%s from a backup was fetched by the partial clone:\n%s", obj, out)
			}
		}
	})

	t.Run("ssh", func(t *testing.T) {
		if _, err := exec.LookPath("ssh"); err != nil {
			t.Skip("OpenSSH client not installed")
		}
		key := filepath.Join(t.TempDir(), "reader")
		if out, err := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "reader", "-f", key).CombinedOutput(); err != nil {
			t.Fatalf("ssh-keygen: %v %s", err, out)
		}
		pub, _ := os.ReadFile(key + ".pub")
		e.do(http.MethodPost, "/api/ssh-keys", map[string]any{"name": "reader", "public_key": string(pub), "scopes": []string{"read"}}, nil)
		sshEnv := []string{"GIT_SSH_COMMAND=ssh -i " + key + " -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null -o LogLevel=ERROR -o BatchMode=yes"}
		url := "ssh://git@" + e.srv.SSHAddr() + "/acme/leak.git"
		if out, err := fetchWith(sshEnv, url, "2", secret); err == nil {
			t.Fatalf("a backed-up commit was fetched by its ID over SSH (protocol v2):\n%s", out)
		} else {
			mustContain(t, out, "gitrepo: refusing to send "+secret)
		}
		if out, err := fetchWith(sshEnv, url, "0", secret); err == nil {
			t.Fatalf("a backed-up commit was fetched by its ID over SSH (protocol v0):\n%s", out)
		}
		if out, err := fetchWith(sshEnv, url, "2", first); err != nil {
			t.Fatalf("a published commit by its ID over SSH: %v\n%s", err, out)
		}
	})
}
