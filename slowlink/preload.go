package slowlink

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/cooperspencer/gickup/gitcmd"
	"github.com/rs/zerolog/log"
)

// BlobsRef holds files of an oversized change, sent ahead in small groups.
const (
	BlobsRef   = "refs/heads/slowlink-blobs"
	localBlobs = "refs/slowlink/blobs"
)

// budget is the most one push should carry. Hosts cut off a request that runs
// too long, about five minutes on github.com.
func (r *run) budget() int64 {
	if r.o.ChunkKB > 0 {
		return int64(r.o.ChunkKB) * 1024
	}
	return 2048 * 1024
}

func (r *run) local(stdin string, args ...string) (string, error) {
	full := append([]string{"-C", r.dir, "-c", "user.name=slowlink", "-c", "user.email=slowlink@localhost", "-c", "commit.gpgsign=false"}, args...)
	cmd := gitcmd.GitCmd{CMD: "git"}.Command(r.ctx(), nil, full...)
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(exitStderr(err)))
	}
	return string(out), nil
}

// size is the approximate number of bytes a push of commit has to carry.
func (r *run) size(commit string, have []string) (int64, error) {
	args := append([]string{"rev-list", "--objects", "--disk-usage", commit}, have...)
	out, err := r.local("", args...)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(out), 10, 64)
}

// uploaded returns the blobs already sent ahead.
func (r *run) uploaded() map[string]bool {
	blobs := map[string]bool{}
	out, err := r.local("", "ls-tree", "-r", "--full-tree", localBlobs)
	if err != nil {
		return blobs
	}
	for _, line := range strings.Split(out, "\n") {
		if fields := strings.Fields(line); len(fields) == 4 {
			blobs[fields[2]] = true
		}
	}
	return blobs
}

// writeTree stores blobs in a two level tree, so each push resends little.
func (r *run) writeTree(blobs map[string]bool) (string, error) {
	groups := map[string]*strings.Builder{}
	for sha := range blobs {
		group := groups[sha[:2]]
		if group == nil {
			group = &strings.Builder{}
			groups[sha[:2]] = group
		}
		fmt.Fprintf(group, "100644 blob %s\t%s\n", sha, sha)
	}
	var root strings.Builder
	for name, entries := range groups {
		tree, err := r.local(entries.String(), "mktree")
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&root, "040000 tree %s\t%s\n", strings.TrimSpace(tree), name)
	}
	tree, err := r.local(root.String(), "mktree")
	return strings.TrimSpace(tree), err
}

// preload sends the files of commit ahead in groups no larger than the budget,
// so the push of the commit itself only has to carry what is left.
func (r *run) preload(commit string, have []string) error {
	out, err := r.local("", append([]string{"rev-list", "--objects", commit}, have...)...)
	if err != nil {
		return err
	}
	var ids strings.Builder
	for _, line := range strings.Split(out, "\n") {
		if sha, _, _ := strings.Cut(line, " "); sha != "" {
			ids.WriteString(sha + "\n")
		}
	}
	out, err = r.local(ids.String(), "cat-file", "--batch-check=%(objectname) %(objecttype) %(objectsize:disk)")
	if err != nil {
		return err
	}

	done := r.uploaded()
	var group []string
	var groupSize int64
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		for _, sha := range group {
			done[sha] = true
		}
		tree, err := r.writeTree(done)
		if err != nil {
			return err
		}
		args := []string{"commit-tree", tree, "-m", "files sent ahead by slowlink"}
		if parent, err := r.local("", "rev-parse", "--verify", "--quiet", localBlobs); err == nil {
			args = append(args, "-p", strings.TrimSpace(parent))
		}
		next, err := r.local("", args...)
		if err != nil {
			return err
		}
		next = strings.TrimSpace(next)
		if err := r.push("+" + next + ":" + BlobsRef); err != nil {
			return err
		}
		if _, err := r.local("", "update-ref", localBlobs, next); err != nil {
			return err
		}
		log.Info().Str("stage", "slowlink").Msgf("sent %d files ahead (%d in total)", len(group), len(done))
		group, groupSize = nil, 0
		return nil
	}

	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[1] != "blob" || done[fields[0]] {
			continue
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return err
		}
		if groupSize+size > r.budget() {
			if err := flush(); err != nil {
				return err
			}
		}
		group = append(group, fields[0])
		groupSize += size
	}
	return flush()
}

// sendHistory uploads the first-parent history of the default branch in steps
// that each fit the budget, keeping progress on the staging ref.
func (r *run) sendHistory(head string, commits []string, have map[string]string) error {
	var base []string
	for _, sha := range have {
		if _, err := r.local("", "cat-file", "-e", sha+"^{commit}"); err == nil {
			base = append(base, "^"+sha)
		}
	}
	for start := 0; start < len(commits); {
		// Find the farthest commit that still fits.
		low, high := start, len(commits)-1
		for low < high {
			mid := (low + high + 1) / 2
			size, err := r.size(commits[mid], base)
			if err != nil {
				return err
			}
			if size <= r.budget() {
				low = mid
			} else {
				high = mid - 1
			}
		}
		size, err := r.size(commits[low], base)
		if err != nil {
			return err
		}
		if size > r.budget() {
			if err := r.preload(commits[low], base); err != nil {
				return err
			}
		}
		if low == len(commits)-1 {
			return nil // the caller sets the branch itself
		}
		// The staging ref is ours, so it may always be overwritten.
		if err := r.push("+" + commits[low] + ":" + StagingRef); err != nil {
			return err
		}
		have[StagingRef] = commits[low]
		base = append(base, "^"+commits[low])
		start = low + 1
		log.Info().Str("stage", "slowlink").Msgf("uploaded %d of %d commits of %s", start, len(commits), head)
	}
	return nil
}
