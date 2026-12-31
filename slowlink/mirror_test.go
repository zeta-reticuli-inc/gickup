package slowlink

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cooperspencer/gickup/types"
)

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func setup(t *testing.T) (src, dst string, o Options) {
	src, dst = t.TempDir(), t.TempDir()
	sh(t, src, "init", "--quiet", "-b", "main")
	sh(t, dst, "init", "--quiet", "--bare", "-b", "main")
	for i := range 10 {
		sh(t, src, "commit", "--quiet", "--allow-empty", "-m", strconv.Itoa(i))
	}
	sh(t, src, "branch", "side", "HEAD~3")
	return src, dst, Options{
		SlowLink:    types.SlowLink{CacheDir: t.TempDir(), ChunkKB: 1},
		Source:      Remote{URL: src},
		Destination: Remote{URL: dst},
	}
}

func refs(t *testing.T, dir string) string {
	return sh(t, dir, "for-each-ref", "--format=%(refname) %(objectname)")
}

func TestMirrorBatchesUpdatesAndPrunes(t *testing.T) {
	src, dst, o := setup(t)
	if err := Mirror(o); err != nil {
		t.Fatal(err)
	}
	if refs(t, src) != refs(t, dst) {
		t.Fatalf("differs:\n%s\n%s", refs(t, src), refs(t, dst))
	}
	sh(t, src, "commit", "--quiet", "--allow-empty", "-m", "more")
	sh(t, src, "branch", "-D", "side")
	if err := Mirror(o); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(refs(t, dst), "refs/heads/side") {
		t.Fatal("deleted a branch without prune")
	}
	o.Prune = true
	if err := Mirror(o); err != nil {
		t.Fatal(err)
	}
	if refs(t, src) != refs(t, dst) {
		t.Fatalf("differs after prune:\n%s", refs(t, dst))
	}
}

func TestMirrorKeepsProgressWhenFinalUpdateIsRefused(t *testing.T) {
	_, dst, o := setup(t)
	hook := filepath.Join(dst, "hooks", "pre-receive")
	script := "#!/bin/sh\nwhile read old new ref; do [ \"$ref\" = refs/heads/main ] && exit 1; done\nexit 0\n"
	if err := os.WriteFile(hook, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	sh(t, dst, "config", "core.hooksPath", filepath.Join(dst, "hooks"))
	if err := Mirror(o); err == nil {
		t.Fatal("expected the refused branch to be reported")
	}
	if !strings.Contains(refs(t, dst), StagingRef) {
		t.Fatal("staged history was lost")
	}
}

func TestMirrorBranchFilter(t *testing.T) {
	_, dst, o := setup(t)
	o.ExcludeBranches = []string{"si*"}
	if err := Mirror(o); err != nil {
		t.Fatal(err)
	}
	if got := refs(t, dst); strings.Contains(got, "side") || !strings.Contains(got, "refs/heads/main") {
		t.Fatalf("unexpected refs:\n%s", got)
	}
}

// A host that refuses large requests must still receive one large commit.
func TestMirrorSplitsAnOversizedCommit(t *testing.T) {
	src, dst, o := setup(t)
	for i := range 8 {
		data := make([]byte, 20*1024)
		if _, err := rand.Read(data); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "file"+strconv.Itoa(i)), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sh(t, src, "add", ".")
	sh(t, src, "commit", "--quiet", "-m", "big")
	o.ChunkKB = 45
	hook := "#!/bin/sh\nn=$(find \"$GIT_QUARANTINE_PATH\" -type f -exec cat {} + | wc -c)\n[ \"$n\" -lt 80000 ] || { echo too big $n; exit 1; }\n"
	if err := os.WriteFile(filepath.Join(dst, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	sh(t, dst, "config", "core.hooksPath", filepath.Join(dst, "hooks"))
	if err := Mirror(o); err != nil {
		t.Fatal(err)
	}
	if refs(t, src) != refs(t, dst) {
		t.Fatalf("differs:\n%s\n%s", refs(t, src), refs(t, dst))
	}
}

func TestLimiterPacesUploads(t *testing.T) {
	l := &limiter{rate: 10000}
	start := time.Now()
	for range 6 {
		l.wait(1000)
	}
	if d := time.Since(start); d < 450*time.Millisecond {
		t.Fatalf("too fast: %s", d)
	}
}
