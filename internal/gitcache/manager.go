package gitcache

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// gitNetworkTimeout caps network-bound git operations (clone, fetch) so a
// half-open TCP connection cannot wedge a worker slot indefinitely.
const gitNetworkTimeout = 10 * time.Minute

// gitLocalTimeout caps local-only git operations (show, log, ls-tree). These
// should be fast; anything beyond this is a hung filesystem or a bug.
const gitLocalTimeout = 2 * time.Minute

// gitWaitDelay is how long Go will wait after killing a git process before
// forcibly closing inherited stdout/stderr pipes. This is what actually reaps
// zombies when a grandchild (git-remote-https) still holds the pipe open —
// see golang/go#23019.
const gitWaitDelay = 5 * time.Second

// gitCommand builds an *exec.Cmd for a git invocation that is safe against
// the zombie/pipe-inheritance trap. On Unix, configureProcessGroup puts git
// in its own process group and overrides Cancel to SIGKILL the whole group
// (including git-remote-https grandchildren). WaitDelay ensures Output/
// CombinedOutput returns even if a grandchild still holds the stdout pipe
// open after git itself has been killed (see golang/go#23019).
// GIT_TERMINAL_PROMPT=0 prevents git from ever blocking on a credential
// prompt. GIT_HTTP_LOW_SPEED_LIMIT/TIME makes libcurl abort connections
// that stall below 1 KB/s for 60s, which is the usual symptom of a
// half-open connection to github.com.
func gitCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.WaitDelay = gitWaitDelay
	configureProcessGroup(cmd)
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_HTTP_LOW_SPEED_LIMIT=1000",
		"GIT_HTTP_LOW_SPEED_TIME=60",
	)
	return cmd
}

// CommitDetails holds full metadata for a single git commit.
type CommitDetails struct {
	Sha         string
	Message     string
	Body        string
	AuthorName  string
	AuthorEmail string
	CommitDate  string // ISO 8601
}

// SubmoduleRef represents a submodule pointer at a specific commit.
type SubmoduleRef struct {
	Path string // submodule path in the repo
	URL  string // submodule remote URL
	Sha  string // commit SHA the submodule points to
}

// SubmoduleBump is one commit's move of one submodule pointer.
type SubmoduleBump struct {
	Commit string // the commit that moved the pointer
	Merge  bool   // Commit is a merge; From is the pointer at its first parent
	Path   string // submodule path in the repo
	URL    string // submodule remote URL, from .gitmodules at Commit
	From   string // pointer before Commit
	To     string // pointer at Commit
}

// Manager manages bare git clones on the local filesystem with per-repo locking.
// Write operations (clone, fetch) take an exclusive lock. Read operations
// (git show, git log, git ls-tree) take a shared lock and run concurrently.
type Manager struct {
	baseDir string
	locks   sync.Map // normalized repo URL → *sync.RWMutex
}

// NewManager creates a Manager that stores bare clones under baseDir.
func NewManager(baseDir string) *Manager {
	return &Manager{baseDir: baseDir}
}

// repoLock returns the RWMutex for the given repo URL, creating one if needed.
func (m *Manager) repoLock(repoURL string) *sync.RWMutex {
	actual, _ := m.locks.LoadOrStore(repoURL, &sync.RWMutex{})
	return actual.(*sync.RWMutex)
}

// repoPath returns the local filesystem path for a bare clone of the given URL.
// Layout: baseDir/<host>/<path>.git
func (m *Manager) repoPath(repoURL string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil {
		return "", fmt.Errorf("parsing repo URL %q: %w", repoURL, err)
	}

	host := u.Host
	if host == "" {
		host = "unknown"
	}
	path := strings.TrimPrefix(u.Path, "/")
	path = strings.TrimSuffix(path, ".git")

	return filepath.Join(m.baseDir, host, path+".git"), nil
}

// EnsureCloned clones the repo as a bare clone if it doesn't exist, or fetches
// all refs if it does. Returns the local path to the bare repo.
func (m *Manager) EnsureCloned(ctx context.Context, repoURL string) (string, error) {
	localPath, err := m.repoPath(repoURL)
	if err != nil {
		return "", err
	}

	mu := m.repoLock(repoURL)
	mu.Lock()
	defer mu.Unlock()

	netCtx, cancel := context.WithTimeout(ctx, gitNetworkTimeout)
	defer cancel()

	if _, err := os.Stat(filepath.Join(localPath, "HEAD")); os.IsNotExist(err) {
		// Clone bare
		if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
			return "", fmt.Errorf("creating parent directory: %w", err)
		}
		cmd := gitCommand(netCtx, "clone", "--bare", repoURL, localPath)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("cloning %s: %w\n%s", repoURL, err, out)
		}
	} else {
		// Fetch all branches and tags with explicit refspec.
		// git clone --bare does not set remote.origin.fetch, so
		// "fetch --all" without a refspec is effectively a no-op.
		cmd := gitCommand(netCtx, "-C", localPath, "fetch", "origin",
			"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*", "--prune")
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("fetching %s: %w\n%s", repoURL, err, out)
		}
	}

	return localPath, nil
}

// ResolveRepo returns the local path for an already-cloned repo without
// fetching. Returns an error if the repo hasn't been cloned yet. Use this
// for read-only operations when the repo is known to be up-to-date.
func (m *Manager) ResolveRepo(_ context.Context, repoURL string) (string, error) {
	localPath, err := m.repoPath(repoURL)
	if err != nil {
		return "", err
	}

	if _, err := os.Stat(filepath.Join(localPath, "HEAD")); os.IsNotExist(err) {
		return "", fmt.Errorf("repo not cloned: %s", repoURL)
	}

	return localPath, nil
}

// GetCommitDetails reads full commit metadata for the given SHA.
func (m *Manager) GetCommitDetails(ctx context.Context, repoPath, sha string) (*CommitDetails, error) {
	localCtx, cancel := context.WithTimeout(ctx, gitLocalTimeout)
	defer cancel()

	// Format: SHA\nsubject\nauthor name\nauthor email\ndate\n\nbody
	format := "%H%n%s%n%aN%n%aE%n%aI"
	cmd := gitCommand(localCtx, "-C", repoPath, "show", "-s", "--format="+format, sha)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git show %s: %w", sha, err)
	}

	lines := strings.SplitN(strings.TrimRight(string(out), "\n"), "\n", 5)
	if len(lines) < 5 {
		return nil, fmt.Errorf("unexpected git show output for %s: got %d lines", sha, len(lines))
	}

	// Get the body separately (everything after the subject line)
	bodyCmd := gitCommand(localCtx, "-C", repoPath, "show", "-s", "--format=%b", sha)
	bodyOut, err := bodyCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git show body %s: %w", sha, err)
	}

	return &CommitDetails{
		Sha:         lines[0],
		Message:     lines[1],
		AuthorName:  lines[2],
		AuthorEmail: lines[3],
		CommitDate:  lines[4],
		Body:        strings.TrimSpace(string(bodyOut)),
	}, nil
}

// ResolveSubmodules parses .gitmodules and git ls-tree at the given SHA to
// find submodule URLs and their pinned commit SHAs.
func (m *Manager) ResolveSubmodules(ctx context.Context, repoPath, sha string) ([]SubmoduleRef, error) {
	localCtx, cancel := context.WithTimeout(ctx, gitLocalTimeout)
	defer cancel()

	// Try to read .gitmodules at the given commit
	cmd := gitCommand(localCtx, "-C", repoPath, "show", sha+":.gitmodules")
	gitmodulesOut, err := cmd.Output()
	if err != nil {
		// No .gitmodules at this commit — not an error, just no submodules
		return nil, nil //nolint:nilerr // intentional: missing .gitmodules means no submodules
	}

	// Parse .gitmodules INI-like format to get path → URL mapping
	pathToURL := parseGitmodules(gitmodulesOut)
	if len(pathToURL) == 0 {
		return nil, nil
	}

	// Use git ls-tree to get the commit SHAs for each submodule path
	lsCmd := gitCommand(localCtx, "-C", repoPath, "ls-tree", sha)
	lsOut, err := lsCmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s: %w", sha, err)
	}

	var refs []SubmoduleRef
	scanner := bufio.NewScanner(bytes.NewReader(lsOut))
	for scanner.Scan() {
		line := scanner.Text()
		// Format: <mode> <type> <sha>\t<path>
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) != 2 {
			continue
		}
		path := parts[1]
		fields := strings.Fields(parts[0])
		if len(fields) < 3 {
			continue
		}
		objType := fields[1]
		objSHA := fields[2]

		// Submodules appear as "commit" type entries
		if objType != "commit" {
			continue
		}

		if repoURL, ok := pathToURL[path]; ok {
			refs = append(refs, SubmoduleRef{
				Path: path,
				URL:  repoURL,
				Sha:  objSHA,
			})
		}
	}

	return refs, scanner.Err()
}

// MaxChangelogCommits is the maximum number of commits returned by ComputeChangelog.
// Prevents unbounded payloads for large version gaps.
const MaxChangelogCommits = 500

// ComputeChangelog returns the list of commits between fromSHA (exclusive) and
// toSHA (inclusive) in reverse chronological order, capped at MaxChangelogCommits.
// Returns truncated=true if there were more commits than the cap.
func (m *Manager) ComputeChangelog(
	ctx context.Context,
	repoPath, fromSHA, toSHA string,
	exclude ...string,
) (commits []CommitDetails, truncated bool, err error) {
	// Five header lines, then the body. The body spans any number of lines,
	// so -z ends each commit with a NUL instead of a newline.
	format := "%H%n%s%n%aN%n%aE%n%aI%n%b"
	rangeSpec := fromSHA + ".." + toSHA
	// Request one extra to detect truncation
	maxCount := fmt.Sprintf("--max-count=%d", MaxChangelogCommits+1)
	localCtx, cancel := context.WithTimeout(ctx, gitLocalTimeout)
	defer cancel()
	args := []string{"-C", repoPath, "log", "-z", maxCount, "--format=" + format, rangeSpec}
	for _, sha := range exclude {
		args = append(args, "^"+sha)
	}
	cmd := gitCommand(localCtx, args...)
	out, outErr := cmd.Output()
	if outErr != nil {
		return nil, false, fmt.Errorf("git log %s: %w", rangeSpec, outErr)
	}

	var result []CommitDetails
	for _, record := range strings.Split(string(out), "\x00") {
		if record == "" {
			continue
		}
		fields := strings.SplitN(record, "\n", 6)
		if len(fields) != 6 {
			return nil, false, fmt.Errorf("unexpected git log output: %d lines in a commit record (want 6)", len(fields))
		}
		result = append(result, CommitDetails{
			Sha:         fields[0],
			Message:     fields[1],
			AuthorName:  fields[2],
			AuthorEmail: fields[3],
			CommitDate:  fields[4],
			Body:        capChangelogBody(strings.TrimSpace(fields[5])),
		})
	}

	if len(result) > MaxChangelogCommits {
		return result[:MaxChangelogCommits], true, nil
	}
	return result, false, nil
}

// ListSubmoduleBumps returns the submodule pointer moves made by the commits
// between fromSHA (exclusive) and toSHA (inclusive), newest first. A merge is
// compared with its first parent: Sponge moves a submodule pointer in the
// merge that brings a branch up, as often as in a commit of its own. Added
// and removed submodules are not moves and are left out.
func (m *Manager) ListSubmoduleBumps(ctx context.Context, repoPath, fromSHA, toSHA string) ([]SubmoduleBump, error) {
	localCtx, cancel := context.WithTimeout(ctx, gitLocalTimeout)
	defer cancel()
	rangeSpec := fromSHA + ".." + toSHA
	maxCount := fmt.Sprintf("--max-count=%d", MaxChangelogCommits)
	cmd := gitCommand(localCtx, "-C", repoPath, "log", "--diff-merges=first-parent", "--raw", "--no-abbrev",
		"--ignore-submodules=none", maxCount, "--format=commit %H %P", rangeSpec)
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git log --raw %s: %w", rangeSpec, err)
	}

	var bumps []SubmoduleBump
	var commit string
	var merge bool
	modulesAt := make(map[string]map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		line := scanner.Text()
		if header, ok := strings.CutPrefix(line, "commit "); ok {
			// Format: commit <sha> <parent>...
			shas := strings.Fields(header)
			commit, merge = shas[0], len(shas) > 2
			continue
		}
		// Format: :<old mode> <new mode> <old sha> <new sha> <status>\t<path>
		meta, path, ok := strings.Cut(line, "\t")
		fields := strings.Fields(strings.TrimPrefix(meta, ":"))
		if !ok || len(fields) != 5 || fields[0] != "160000" || fields[1] != "160000" {
			continue
		}
		pathToURL, seen := modulesAt[commit]
		if !seen {
			// A commit without .gitmodules has no URL to report.
			gitmodules, _ := gitCommand(localCtx, "-C", repoPath, "show", commit+":.gitmodules").Output()
			pathToURL = parseGitmodules(gitmodules)
			modulesAt[commit] = pathToURL
		}
		if repoURL, ok := pathToURL[path]; ok {
			bumps = append(bumps, SubmoduleBump{
				Commit: commit,
				Merge:  merge,
				Path:   path,
				URL:    repoURL,
				From:   fields[2],
				To:     fields[3],
			})
		}
	}
	return bumps, scanner.Err()
}

// parseGitmodules parses a .gitmodules file and returns a map of path → URL.
func parseGitmodules(data []byte) map[string]string {
	pathToURL := make(map[string]string)

	var currentPath, currentURL string
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		if strings.HasPrefix(line, "[submodule ") {
			// Flush previous entry
			if currentPath != "" && currentURL != "" {
				pathToURL[currentPath] = currentURL
			}
			currentPath = ""
			currentURL = ""
			continue
		}

		if idx := strings.IndexByte(line, '='); idx > 0 {
			key := strings.TrimSpace(line[:idx])
			value := strings.TrimSpace(line[idx+1:])
			switch key {
			case "path":
				currentPath = value
			case "url":
				currentURL = value
			}
		}
	}
	// Flush last entry
	if currentPath != "" && currentURL != "" {
		pathToURL[currentPath] = currentURL
	}

	return pathToURL
}
