package gitcache

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// TreeEntry is one entry of `git ls-tree -r`: Mode is git's octal mode
// (100644/100755 regular file, 120000 symlink, 160000 gitlink), Type is
// "blob" or "commit" (gitlink), SHA the object id, Path the raw repo path.
type TreeEntry struct {
	Mode string
	Type string
	SHA  string
	Path string
}

// IsRegularFile reports whether e is a plain (possibly executable) file.
func (e TreeEntry) IsRegularFile() bool {
	return e.Type == "blob" && (e.Mode == "100644" || e.Mode == "100755")
}

// Runner returns the cache's git runner (with its configured timeouts), for
// callers that work in their own directories, such as the native import.
func (c *Cache) Runner() *GitRunner { return c.git }

// runRaw is run() without the output trimming: it returns stdout byte for
// byte, which file content and NUL-delimited listings need. stdin may be nil.
func (g *GitRunner) runRaw(dir string, stdin io.Reader, args ...string) ([]byte, error) {
	timeout := g.localOpTimeout()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.WaitDelay = 5 * time.Second
	configureProcessGroup(cmd)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), gitIdentityEnv("", "", "", "")...)
	cmd.Stdin = stdin
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("%w after %s: git %s: %v", ErrGitOpTimedOut, timeout, args[0], err)
		}
		return nil, fmt.Errorf("git %s: %w\n%s", args[0], err, errOut.String())
	}
	return out.Bytes(), nil
}

// LsTree lists every entry reachable from rev's tree, recursively, with raw
// (unquoted) paths. Gitlinks appear as Type "commit".
func (g *GitRunner) LsTree(dir, rev string) ([]TreeEntry, error) {
	out, err := g.runRaw(dir, nil, "ls-tree", "-r", "-z", "--full-tree", rev)
	if err != nil {
		return nil, err
	}
	var entries []TreeEntry
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		// "<mode> SP <type> SP <object> TAB <path>"
		meta, path, ok := bytes.Cut(rec, []byte{'\t'})
		if !ok {
			return nil, fmt.Errorf("git ls-tree: malformed entry %q", rec)
		}
		f := strings.Fields(string(meta))
		if len(f) != 3 {
			return nil, fmt.Errorf("git ls-tree: malformed entry %q", rec)
		}
		entries = append(entries, TreeEntry{Mode: f[0], Type: f[1], SHA: f[2], Path: string(path)})
	}
	return entries, nil
}

// ReadBlobs returns the raw content of each blob in shas, keyed by sha, in a
// single `git cat-file --batch` run.
func (g *GitRunner) ReadBlobs(dir string, shas []string) (map[string][]byte, error) {
	out := make(map[string][]byte, len(shas))
	if len(shas) == 0 {
		return out, nil
	}
	raw, err := g.runRaw(dir, strings.NewReader(strings.Join(shas, "\n")+"\n"), "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	r := bufio.NewReader(bytes.NewReader(raw))
	for _, want := range shas {
		header, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("git cat-file: reading header for %s: %w", want, err)
		}
		// "<sha> <type> <size>\n", or "<sha> missing\n"
		f := strings.Fields(header)
		if len(f) != 3 || f[0] != want || f[1] != "blob" {
			return nil, fmt.Errorf("git cat-file: unexpected header %q for %s", strings.TrimSpace(header), want)
		}
		size, err := strconv.ParseInt(f[2], 10, 64)
		if err != nil || size < 0 {
			return nil, fmt.Errorf("git cat-file: bad size in %q", strings.TrimSpace(header))
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, fmt.Errorf("git cat-file: reading %s: %w", want, err)
		}
		if b, err := r.ReadByte(); err != nil || b != '\n' {
			return nil, fmt.Errorf("git cat-file: missing terminator after %s", want)
		}
		out[want] = data
	}
	return out, nil
}

// CurrentBranch returns the branch HEAD points at in dir.
func (g *GitRunner) CurrentBranch(dir string) (string, error) {
	return g.run(dir, "symbolic-ref", "--short", "HEAD")
}

// RemoteBranchHead asks the remote (with credJSON applied) for the commit
// branch currently points at, without touching any local clone.
func (g *GitRunner) RemoteBranchHead(remoteURL, credJSON, branch string) (string, error) {
	authedURL, applied := credentialedURLWithStatus(remoteURL, credJSON)
	warnIfCredsUnusable(remoteURL, credJSON, applied)
	dir, err := os.MkdirTemp("", "pubobs-lsremote-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	ref := "refs/heads/" + branch
	out, err := g.runNetwork(dir, g.fetchTimeout(), "ls-remote", "--", authedURL, ref)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && name == ref {
			return sha, nil
		}
	}
	return "", fmt.Errorf("branch %q not found on the remote", branch)
}

// CommitInfo is one commit of a first-parent log.
type CommitInfo struct {
	SHA         string
	AuthorName  string
	AuthorEmail string
	AuthorTime  time.Time
	Subject     string // git's subject: the first paragraph, joined into one line
}

// FirstParentLog returns the most recent max commits of rev's first-parent
// chain (all of them when max <= 0), oldest first. Merge commits appear once,
// as the commit on the chain; commits reachable only through a merge's other
// parents are not listed.
func (g *GitRunner) FirstParentLog(dir, rev string, max int) ([]CommitInfo, error) {
	args := []string{"-c", "log.showSignature=false", "log", "--first-parent", "--reverse", "--no-color", "-z",
		"--format=%H%x00%an%x00%ae%x00%at%x00%s"}
	if max > 0 {
		// --max-count limits before --reverse reorders: the newest max.
		args = append(args, "--max-count="+strconv.Itoa(max))
	}
	args = append(args, rev, "--")
	out, err := g.runRaw(dir, nil, args...)
	if err != nil {
		return nil, err
	}
	// -z ends each record with NUL; the fields are NUL-separated as well.
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(fields) == 1 && fields[0] == "" {
		return nil, nil
	}
	const n = 5
	if len(fields)%n != 0 {
		return nil, fmt.Errorf("git log: malformed output (%d fields)", len(fields))
	}
	commits := make([]CommitInfo, 0, len(fields)/n)
	for i := 0; i < len(fields); i += n {
		secs, err := strconv.ParseInt(fields[i+3], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("git log: bad author time %q for %s", fields[i+3], fields[i])
		}
		commits = append(commits, CommitInfo{
			SHA:         fields[i],
			AuthorName:  fields[i+1],
			AuthorEmail: fields[i+2],
			AuthorTime:  time.Unix(secs, 0).UTC(),
			Subject:     fields[i+4],
		})
	}
	return commits, nil
}

// PathAt names a path at a commit.
type PathAt struct {
	Commit string
	Path   string
}

// PathBlobsAt returns the blob SHA of each query's path at its commit, in a
// single `git cat-file --batch-check` run. A query resolves to "" when the
// commit is not a full hex object id of a commit in dir, or the path is
// absent there or is not a blob; such queries are not errors.
func (g *GitRunner) PathBlobsAt(dir string, queries []PathAt) (map[PathAt]string, error) {
	out := make(map[PathAt]string, len(queries))
	var asked []PathAt
	var in strings.Builder
	for _, q := range queries {
		if _, done := out[q]; done {
			continue
		}
		out[q] = ""
		if !isFullHexSHA(q.Commit) || q.Path == "" || strings.ContainsAny(q.Path, "\n\r\x00") {
			continue
		}
		asked = append(asked, q)
		// ^{commit} makes a tree or blob id resolve to nothing.
		in.WriteString(q.Commit + "^{commit}:" + q.Path + "\n")
	}
	if len(asked) == 0 {
		return out, nil
	}
	raw, err := g.runRaw(dir, strings.NewReader(in.String()), "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	if len(lines) != len(asked) {
		return nil, fmt.Errorf("git cat-file: %d answers for %d queries", len(lines), len(asked))
	}
	for i, line := range lines {
		// "<oid> <type> <size>", or "<query> missing" / "<query> ambiguous".
		f := strings.Fields(line)
		if len(f) == 3 && f[1] == "blob" && isFullHexSHA(f[0]) {
			out[asked[i]] = f[0]
		}
	}
	return out, nil
}

// isFullHexSHA reports whether s is a full SHA-1 or SHA-256 object id.
func isFullHexSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
