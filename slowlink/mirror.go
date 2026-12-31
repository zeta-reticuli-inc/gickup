// Package slowlink mirrors a repository over a slow or unreliable uplink.
//
// It keeps a bare cache between runs, sends the default branch's history in
// small batches so an interrupted run resumes where it stopped, uploads LFS
// objects first, and never applies a total timeout to a transfer.
package slowlink

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cooperspencer/gickup/gitcmd"
	"github.com/cooperspencer/gickup/types"
	"github.com/rs/zerolog/log"
)

// StagingRef holds partially uploaded history until the real branch can be set.
const StagingRef = "refs/heads/slowlink-staging"

// Remote is one end of a mirror.
type Remote struct {
	URL  string
	Auth *gitcmd.Auth
}

// Options describes one mirror run.
type Options struct {
	types.SlowLink
	Source      Remote
	Destination Remote
	LFS         bool
	Force       bool
	// SetDefault, if set, makes branch the destination's default branch.
	SetDefault func(branch string) error
}

var locks sync.Map

type run struct {
	o     Options
	dir   string
	proxy string
	retry time.Duration
}

func (r *run) ctx() context.Context { return context.Background() }

func (r *run) git(auth *gitcmd.Auth, viaProxy bool, args ...string) (string, error) {
	stall := r.o.StallSeconds
	if stall <= 0 {
		stall = 600
	}
	full := append([]string{"-C", r.dir,
		"-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime=" + strconv.Itoa(stall),
		// Parallel or impatient LFS uploads time out on a thin link.
		"-c", "pack.useSparse=false", // exclude files already sent ahead
		"-c", "lfs.locksverify=false",
		"-c", "lfs.concurrenttransfers=1", "-c", "lfs.activitytimeout=" + strconv.Itoa(stall),
	}, r.pinLFS(args)...)
	cmd := gitcmd.GitCmd{CMD: "git"}.Command(r.ctx(), auth, full...)
	if viaProxy && r.proxy != "" {
		if cmd.Env == nil {
			cmd.Env = os.Environ()
		}
		cmd.Env = append(cmd.Env, "https_proxy="+r.proxy, "HTTPS_PROXY="+r.proxy, "NO_PROXY=", "no_proxy=")
	}
	out, err := cmd.Output()
	if err != nil {
		msg := err.Error()
		if stderr := exitStderr(err); stderr != "" {
			msg = stderr
		}
		if auth != nil && auth.Password != "" {
			msg = strings.ReplaceAll(msg, auth.Password, "***")
		}
		return "", fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(msg))
	}
	return string(out), nil
}

// pinLFS puts the large-file endpoints of an LFS command in the command line,
// which outranks the .lfsconfig anyone who can push to the source may commit.
func (r *run) pinLFS(args []string) []string {
	if len(args) < 2 || args[0] != "lfs" {
		return args
	}
	remote := r.o.Source
	if args[1] == "push" {
		remote = r.o.Destination
	}
	if !strings.HasPrefix(remote.URL, "http") {
		return args // local path: no credentials to protect
	}
	endpoint := strings.TrimSuffix(strings.TrimSuffix(remote.URL, "/"), ".git") + ".git/info/lfs"
	var pins []string
	for _, key := range []string{"lfs.url", "lfs.pushurl",
		"remote.source.lfsurl", "remote.source.lfspushurl",
		"remote.destination.lfsurl", "remote.destination.lfspushurl"} {
		pins = append(pins, "-c", key+"="+endpoint)
	}
	return append(pins, args...)
}

// scoped limits a remote's credentials to the host in its URL.
func scoped(remote Remote) Remote {
	if u, err := url.Parse(remote.URL); err == nil && remote.Auth != nil && u.Host != "" {
		auth := *remote.Auth
		auth.Host = u.Host
		remote.Auth = &auth
	}
	return remote
}

func (r *run) push(args ...string) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		full := append([]string{"push", "--quiet", "destination"}, args...)
		if _, err = r.git(r.o.Destination.Auth, true, full...); err == nil {
			return nil
		}
		if strings.Contains(err.Error(), "rejected") {
			return err // retrying a refused update cannot help
		}
		time.Sleep(time.Duration(attempt) * r.retry)
	}
	return err
}

func (r *run) refs(remote string, auth *gitcmd.Auth, viaProxy bool) (map[string]string, error) {
	out, err := r.git(auth, viaProxy, "ls-remote", "--heads", "--tags", "--refs", remote)
	if err != nil {
		return nil, err
	}
	refs := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if sha, ref, ok := strings.Cut(line, "\t"); ok {
			refs[ref] = sha
		}
	}
	return refs, nil
}

func (r *run) defaultBranch() (string, error) {
	out, err := r.git(r.o.Source.Auth, false, "ls-remote", "--symref", "source", "HEAD")
	if err != nil {
		return "", err
	}
	line, _, _ := strings.Cut(out, "\n")
	ref, _, ok := strings.Cut(strings.TrimPrefix(line, "ref: "), "\t")
	if !ok || !strings.HasPrefix(ref, "refs/heads/") {
		return "", errors.New("source has no default branch")
	}
	return ref, nil
}

// missing lists the first-parent commits of ref the destination does not have.
func (r *run) missing(ref string, have map[string]string) ([]string, error) {
	args := []string{"rev-list", "--first-parent", "--reverse", ref}
	for _, sha := range have {
		if _, err := r.git(nil, false, "cat-file", "-e", sha+"^{commit}"); err == nil {
			args = append(args, "^"+sha)
		}
	}
	out, err := r.git(nil, false, args...)
	return strings.Fields(out), err
}

// wanted reports whether a branch passes the configured filters. Tags and the
// default branch are always mirrored. A trailing * matches any suffix.
func (r *run) wanted(ref string) bool {
	name, isBranch := strings.CutPrefix(ref, "refs/heads/")
	if !isBranch {
		return true
	}
	if matches(r.o.ExcludeBranches, name) {
		return false
	}
	return len(r.o.Branches) == 0 || matches(r.o.Branches, name)
}

func matches(patterns []string, name string) bool {
	for _, pattern := range patterns {
		prefix, wildcard := strings.CutSuffix(pattern, "*")
		if name == pattern || (wildcard && strings.HasPrefix(name, prefix)) {
			return true
		}
	}
	return false
}

// removeLocks deletes lock files left by a killed git. The caller is the only
// user of the cache.
func removeLocks(dir string) {
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(path, ".lock") {
			_ = os.Remove(path)
		}
		return nil
	})
}

// Mirror makes the destination's branches and tags match the source.
func Mirror(o Options) error {
	if o.CacheDir == "" {
		return errors.New("slowlink.cachedir is required")
	}
	o.Source, o.Destination = scoped(o.Source), scoped(o.Destination)
	r := &run{o: o, retry: 30 * time.Second}
	r.dir = filepath.Join(o.CacheDir, fmt.Sprintf("%x.git", sha256.Sum256([]byte(o.Source.URL+"\x00"+o.Destination.URL))))
	lock, _ := locks.LoadOrStore(r.dir, &sync.Mutex{})
	mutex := lock.(*sync.Mutex)
	if !mutex.TryLock() {
		log.Info().Str("stage", "slowlink").Msg("previous run is still uploading, skipping")
		return nil
	}
	defer mutex.Unlock()

	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return err
	}
	// A killed run can leave lock files or a half-made cache; both must heal.
	removeLocks(r.dir)
	for _, args := range [][]string{
		{"init", "--bare", "--quiet"},
		{"config", "remote.source.url", o.Source.URL},
		{"config", "remote.destination.url", o.Destination.URL},
	} {
		if _, err := r.git(nil, false, args...); err != nil {
			return err
		}
	}
	if o.RateLimitKBps > 0 || o.LowPriority {
		proxyURL, stop, err := startProxy(o.RateLimitKBps*1024, o.LowPriority)
		if err != nil {
			return err
		}
		defer stop()
		r.proxy = proxyURL
	}
	return r.mirror()
}

func (r *run) mirror() error {
	if _, err := r.git(r.o.Source.Auth, false, "fetch", "--quiet", "--prune", "source", "+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"); err != nil {
		return err
	}
	want, err := r.refs("source", r.o.Source.Auth, false)
	if err != nil {
		return err
	}
	if len(want) == 0 {
		// Never treat an empty source as "delete everything", nor as success.
		return errors.New("source has no branches or tags, nothing mirrored")
	}
	if r.o.LFS {
		if _, err := r.git(r.o.Source.Auth, false, "lfs", "fetch", "--all", "source"); err != nil {
			return err
		}
		if err := r.pushLFS(); err != nil {
			return err
		}
	}
	have, err := r.refs("destination", r.o.Destination.Auth, true)
	if err != nil {
		return err
	}
	head, err := r.defaultBranch()
	if err != nil {
		return err
	}

	spec := func(ref, sha string) string {
		if r.o.Force {
			return "+" + sha + ":" + ref
		}
		return sha + ":" + ref
	}
	var failures []error

	if sha := want[head]; sha != "" && have[head] != sha {
		commits, err := r.missing(head, have)
		if err != nil {
			return err
		}
		if err := r.sendHistory(head, commits, have); err != nil {
			return err
		}
		if err := r.push(spec(head, sha)); err != nil {
			failures = append(failures, err)
		} else {
			have[head] = sha
		}
	}

	// All changed refs go in one push: one negotiation and one pack, so shared
	// objects cross the uplink once. git reports each refused ref separately.
	var specs []string
	for ref, sha := range want {
		if ref != head && ref != StagingRef && have[ref] != sha && r.wanted(ref) {
			specs = append(specs, spec(ref, sha))
		}
	}
	sort.Strings(specs)
	if len(specs) > 0 {
		if err := r.push(specs...); err != nil {
			// Too big for one request: send what still differs ref by ref.
			for _, one := range specs {
				if err := r.push(one); err != nil {
					failures = append(failures, err)
				}
			}
		}
	}

	if r.o.SetDefault != nil && have[head] != "" {
		if err := r.o.SetDefault(strings.TrimPrefix(head, "refs/heads/")); err != nil {
			failures = append(failures, err)
		}
	}
	// Staging refs are only dropped once the default branch holds the history.
	if have[head] == want[head] {
		remote, err := r.refs("destination", r.o.Destination.Auth, true)
		if err != nil {
			return err
		}
		for _, ref := range []string{StagingRef, BlobsRef} {
			if _, ok := remote[ref]; ok {
				if err := r.push(":" + ref); err != nil {
					failures = append(failures, err)
				}
			}
			delete(have, ref)
		}
	}
	if r.o.Prune {
		var deletes []string
		for ref := range have {
			if _, ok := want[ref]; (!ok || !r.wanted(ref)) && ref != StagingRef && ref != BlobsRef && ref != head {
				deletes = append(deletes, ":"+ref)
			}
		}
		sort.Strings(deletes)
		if len(deletes) > 0 {
			if err := r.push(deletes...); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}
