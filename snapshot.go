// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
)

// 🎯T72.1: a snapshot is a working tree as it is on disk, addressed by
// content (docs/design/cross-machine.md section 6). workspace.go brings
// another directory to one.

// EntryFile and EntrySymlink are the types of a SnapshotEntry.
const (
	EntryFile    = "file"
	EntrySymlink = "symlink"
)

// SnapshotEntry is one file or symlink. Directories are not listed: an
// empty one is not part of a snapshot, as it is not part of a git tree.
type SnapshotEntry struct {
	Path   string `json:"path"` // relative to the root, "/" separated
	Type   string `json:"type"`
	Exec   bool   `json:"exec,omitempty"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`           // of the content, or of the link's target text
	Target string `json:"target,omitempty"` // of a symlink, as written; never followed
}

// Withheld is something in the tree that the snapshot leaves out. Files git
// ignores are listed only when a declared input names one.
type Withheld struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
	Input  bool   `json:"input,omitempty"` // a declared input names it, or names into it
}

// Snapshot is a manifest of a working tree.
type Snapshot struct {
	RootHash string          `json:"root"`    // SHA-256 over Entries
	Entries  []SnapshotEntry `json:"entries"` // sorted by Path
	Withheld []Withheld      `json:"withheld,omitempty"`
}

// WithheldInputs is what the declared inputs name and the snapshot leaves
// out: what a build of it elsewhere will miss.
func (s *Snapshot) WithheldInputs() []Withheld {
	return slices.DeleteFunc(slices.Clone(s.Withheld), func(w Withheld) bool { return !w.Input })
}

// Size is the number of content bytes the snapshot names.
func (s *Snapshot) Size() int64 {
	var n int64
	for _, e := range s.Entries {
		n += e.Size
	}
	return n
}

func (s *Snapshot) computeRoot() string {
	h := sha256.New()
	io.WriteString(h, "cv snapshot 1\n")
	for _, e := range s.Entries {
		// NUL cannot occur in a path or a link target, so no two
		// manifests share an encoding.
		fmt.Fprintf(h, "%s\x00%s\x00%t\x00%d\x00%s\x00%s\x00", e.Path, e.Type, e.Exec, e.Size, e.SHA256, e.Target)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// validate checks a manifest that may have come from another machine.
func (s *Snapshot) validate() error {
	if got := s.computeRoot(); got != s.RootHash {
		return fmt.Errorf("snapshot: the manifest hashes to %s, not its stated root %s", got, s.RootHash)
	}
	seen := make(map[string]bool, len(s.Entries))
	sizes := make(map[string]int64)
	for i, e := range s.Entries {
		if err := checkSnapshotPath(e.Path); err != nil {
			return err
		}
		if e.Type != EntryFile && e.Type != EntrySymlink {
			return fmt.Errorf("snapshot: %q has unknown type %q", e.Path, e.Type)
		}
		if !validDigest(e.SHA256) || e.SHA256 != strings.ToLower(e.SHA256) || e.Size < 0 {
			return fmt.Errorf("snapshot: %q has a malformed hash or size", e.Path)
		}
		if e.Type == EntrySymlink {
			if e.Exec || e.Size != int64(len(e.Target)) || e.Target == "" || !utf8.ValidString(e.Target) || strings.ContainsRune(e.Target, 0) || hashString(e.Target) != e.SHA256 {
				return fmt.Errorf("snapshot: symlink %q has inconsistent metadata", e.Path)
			}
		} else {
			if size, ok := sizes[e.SHA256]; e.Target != "" || (ok && size != e.Size) {
				return fmt.Errorf("snapshot: file %q has inconsistent metadata", e.Path)
			}
			sizes[e.SHA256] = e.Size
		}
		if i > 0 && s.Entries[i-1].Path >= e.Path {
			return fmt.Errorf("snapshot: %q is out of order", e.Path)
		}
		for d := path.Dir(e.Path); d != "."; d = path.Dir(d) {
			if seen[d] {
				return fmt.Errorf("snapshot: %q is inside %q, which is not a directory", e.Path, d)
			}
		}
		seen[e.Path] = true
	}
	return nil
}

func checkSnapshotPath(p string) error {
	if !utf8.ValidString(p) {
		return fmt.Errorf("snapshot: the file name %q is not UTF-8", p)
	}
	if p == "." || strings.ContainsRune(p, 0) || path.Clean(p) != p || !filepath.IsLocal(filepath.FromSlash(p)) {
		return fmt.Errorf("snapshot: %q is not a path inside the tree", p)
	}
	for part := range strings.SplitSeq(p, "/") {
		if cvOrGitDir(part) {
			return fmt.Errorf("snapshot: %q is inside a %s directory", p, strings.ToLower(part))
		}
	}
	return nil
}

func cvOrGitDir(name string) bool {
	return strings.EqualFold(name, ".git") || strings.EqualFold(name, stateDir)
}

// credentialNames are file and directory names that look like secrets.
// They match whatever their case: "KEY.PEM" is one too. Only a runner's
// grant can release one (🎯T72.3); the project cannot.
var credentialNames = []string{
	".env*", "*.env", "*.pem", "*.key", "*.p12", "*.keystore", ".netrc", ".npmrc",
	// ssh's private key names, exactly: id_* took source files with it. A key
	// kept under another name is found by its header.
	"id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "id_ecdsa_sk", "id_ed25519_sk", "credentials*.json",
	"*.p8", "*.pfx", "*.jks", "_netrc", ".pypirc", ".git-credentials", ".ssh", ".aws", ".gnupg", ".azure",
	"application_default_credentials.json", "service-account*.json", "client_secret*.json",
	"*.keychain", "*.keychain-db", "*.token", "token.json",
	".credentials.json", ".dev.vars", ".mcp.json", ".pgpass", ".vault-token", ".*_history", "*.tfstate", "*.tfstate.*",
}

var credentialPaths = []string{".config/gcloud", ".docker/config.json", ".kube/config", ".config/gh/hosts.yml", ".cargo/credentials*"}

const neverSent = "never sent"

// withholding decides which paths stay behind. It remembers directories,
// which many paths share.
type withholding map[string]*Withheld

// of returns the part of p that must stay behind and why, or nil.
func (dirs withholding) of(p string) *Withheld {
	if w, seen := dirs[p]; seen {
		return w
	}
	parent, name := path.Split(p)
	if parent != "" {
		parent = parent[:len(parent)-1]
		w := dirs.of(parent)
		dirs[parent] = w
		if w != nil {
			return w
		}
	}
	if cvOrGitDir(name) {
		return &Withheld{Path: p, Reason: neverSent}
	}
	name = strings.ToLower(name)
	for _, pattern := range credentialNames {
		if ok, _ := path.Match(pattern, name); ok {
			return &Withheld{Path: p, Reason: "looks like a credential (" + pattern + ")"}
		}
	}
	for tail := strings.ToLower(p); strings.Contains(tail, "/"); {
		for _, pattern := range credentialPaths {
			ok, _ := path.Match(pattern, tail)
			if ok {
				return &Withheld{Path: p, Reason: "looks like a credential (" + pattern + ")"}
			}
		}
		_, tail, _ = strings.Cut(tail, "/")
	}
	return nil
}

// SnapshotArgs says what to take a snapshot of.
type SnapshotArgs struct {
	Dir   string         // the project root
	Cache *SnapshotCache // hashes from the previous snapshot of Dir; nil hashes every file
	// Inputs are the files the project declares it reads: paths or globs
	// relative to Dir, "**" matching any depth. Graph.DeclaredInputs
	// supplies them. A pattern of nothing but wildcards declares nothing.
	Inputs []string
	Log    io.Writer // where withheld declared inputs are reported; nil is stderr
}

// ErrNothingDeclared refuses a tree that no repository describes and that
// declares no inputs. Its every file is never sent.
var ErrNothingDeclared = errors.New("not a git repository, and no inputs are declared: cv does not send every file; declare what the build reads ([reads: <glob>] or prerequisites), or git init and git add the project")

// UndeclaredFilesError reports files that are neither tracked nor declared.
// They may be part of the work or may be anyone's notes, so no snapshot is
// taken rather than one that silently leaves them out.
type UndeclaredFilesError struct {
	Paths []string
}

func (e *UndeclaredFilesError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d untracked file(s) are neither in git nor declared as inputs, so no snapshot was taken:", len(e.Paths))
	const shown = 40
	for _, p := range e.Paths[:min(len(e.Paths), shown)] {
		fmt.Fprintf(&b, "\n  %q", p)
	}
	if n := len(e.Paths) - shown; n > 0 {
		fmt.Fprintf(&b, "\n  and %d more (git status --porcelain --untracked-files=all)", n)
	}
	b.WriteString("\nTrack what the build needs (git add -N <file> is enough), declare it ([reads: <glob>] or a prerequisite), ignore the rest in git, or run the goal here without a runner.")
	return b.String()
}

// TakeSnapshot lists the working tree at args.Dir and hashes each file.
// Under git that is the tracked files, intent-to-add included, and the
// untracked files that a declared input matches, submodules included, as
// they are on disk; any other untracked file that git does not ignore is an
// UndeclaredFilesError. A tree with no repository is what its declared
// inputs match, and ErrNothingDeclared without any. In both, the
// withholding rules then apply.
//
// Each entry is exact: a file that changes while it is read is read again.
// The files are not all read at one instant, so an edit made meanwhile to
// two files can be half in the snapshot, as it can be in a local build.
func TakeSnapshot(ctx context.Context, args *SnapshotArgs) (*Snapshot, error) {
	return takeSnapshot(ctx, args, nil)
}

type snapshotTimings struct {
	enumerate time.Duration
	read      time.Duration
	manifest  time.Duration
}

func takeSnapshot(ctx context.Context, args *SnapshotArgs, timing *snapshotTimings) (*Snapshot, error) {
	start := time.Now()
	dir, err := filepath.Abs(args.Dir)
	if err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	view := diskNames{root: root}
	inputs := parseInputs(args.Inputs)
	listing, err := listTree(ctx, &view, inputs)
	if err != nil {
		return nil, fmt.Errorf("snapshot of %s: %w", dir, err)
	}
	if snapshotHooks.listed != nil {
		snapshotHooks.listed()
	}
	s := &Snapshot{Withheld: listing.withheld}
	withheld, reported := withholding{}, map[string]bool{}
	var names []string
	for _, p := range slices.Compact(slices.Sorted(slices.Values(listing.paths))) {
		if w := withheld.of(p); w != nil {
			if !reported[w.Path] {
				reported[w.Path] = true
				s.Withheld = append(s.Withheld, *w)
			}
			continue
		}
		if err := checkSnapshotPath(p); err != nil {
			return nil, err
		}
		names = append(names, p)
	}
	if timing != nil {
		timing.enumerate = time.Since(start)
		start = time.Now()
	}

	cache := args.Cache
	if cache == nil {
		cache = &SnapshotCache{}
	}
	found, err := cache.readRoot(ctx, &view, names)
	if err != nil {
		return nil, fmt.Errorf("snapshot of %s: %w", dir, err)
	}
	if timing != nil {
		timing.read = time.Since(start)
		start = time.Now()
	}
	for _, p := range names {
		switch f := found[p]; f.state {
		case onDisk:
			if f.privateKey {
				s.Withheld = append(s.Withheld, Withheld{Path: p, Reason: "contains a private-key header"})
			} else {
				s.Entries = append(s.Entries, f.entry)
			}
		case otherKind:
			s.Withheld = append(s.Withheld, Withheld{Path: p, Reason: "not a file, a directory or a symlink"})
		}
	}
	if err := s.markInputs(&view, inputs, listing); err != nil {
		return nil, fmt.Errorf("snapshot of %s: %w", dir, err)
	}
	slices.SortFunc(s.Withheld, func(a, b Withheld) int { return strings.Compare(a.Path, b.Path) })
	s.RootHash = s.computeRoot()
	s.reportWithheld(args.Log)
	if timing != nil {
		timing.manifest = time.Since(start)
	}
	return s, nil
}

// snapshotHooks, set only by tests, change a tree at the moments a
// concurrent process could.
var snapshotHooks struct {
	listed func()           // the names are known and no content is read
	git    func(dir string) // git is about to run in dir
	dir    func(rel string) // the walk is about to read directory rel
}

// --- which files ---

// markInputs flags what is withheld and declared, and adds the declared
// files that git ignores, which are otherwise not listed at all.
func (s *Snapshot) markInputs(view *diskNames, inputs inputSet, listing *treeListing) error {
	for i := range s.Withheld {
		w := &s.Withheld[i]
		_, entry, err := view.lookup(w.Path)
		if err != nil {
			return err
		}
		directory := entry != nil && entry.IsDir() || w.Reason == "submodule not checked out"
		w.Input = w.Input || inputs.match(w.Path) || directory && inputs.below(w.Path)
	}
	if !listing.git {
		return nil
	}
	listed := make(map[string]bool, len(listing.paths))
	for _, p := range listing.paths {
		listed[p] = true
	}
	for _, w := range s.Withheld {
		listed[w.Path] = true
	}
	withheld := withholding{}
	for _, p := range inputs.literals {
		actual, entry, err := view.lookup(p)
		if err != nil {
			return err
		}
		// Anything under a path already reported is covered by it.
		covered := false
		for at := actual; entry != nil && at != "." && !covered; at = path.Dir(at) {
			covered = listed[at]
		}
		if entry != nil && !entry.IsDir() && !covered && withheld.of(actual) == nil {
			listed[actual] = true
			s.Withheld = append(s.Withheld, Withheld{Path: actual, Reason: "ignored by git", Input: true})
		}
	}
	return nil
}

func (s *Snapshot) reportWithheld(log io.Writer) {
	if log == nil {
		log = os.Stderr
	}
	others := 0
	for _, w := range s.Withheld {
		if w.Input {
			fmt.Fprintf(log, "cv: snapshot leaves out %q, which the declared inputs name: %s\n", w.Path, w.Reason)
		} else if w.Reason != neverSent {
			others++
		}
	}
	if others > 0 {
		fmt.Fprintf(log, "cv: snapshot leaves out %d other path(s) as credentials or as not sendable\n", others)
	}
}

type treeListing struct {
	git      bool
	paths    []string
	withheld []Withheld
}

func listTree(ctx context.Context, view *diskNames, inputs inputSet) (*treeListing, error) {
	inGit, err := gitOwns(ctx, view.root)
	if err != nil {
		return nil, err
	}
	l := &treeListing{git: inGit}
	if !inGit {
		if len(inputs.patterns) == 0 {
			return nil, ErrNothingDeclared
		}
		return l, l.addDeclared(view.root, inputs)
	}
	var undeclared []string
	if err := l.addGit(ctx, view, view.root, "", inputs, &undeclared); err != nil {
		return nil, err
	}
	if len(undeclared) > 0 {
		slices.Sort(undeclared)
		return nil, &UndeclaredFilesError{Paths: undeclared}
	}
	return l, nil
}

// gitOwns reports whether a repository's rules decide which files of dir
// count. Once a repository is found, git's failing is an error: the
// alternative, every file, would include the ignored ones.
func gitOwns(ctx context.Context, root *os.Root) (bool, error) {
	dir := root.Name()
	for d := dir; ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			if d == dir {
				return true, nil
			}
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		if d == filepath.Dir(d) {
			return false, nil
		}
	}
	// dir is below another project's root. If that repository ignores dir
	// and tracks nothing in it, dir is not that project's.
	out, err := gitOutput(ctx, root, "ls-files", "-z")
	if err != nil {
		return false, err
	}
	if len(out) > 0 {
		return true, nil
	}
	_, err = gitOutput(ctx, root, "check-ignore", "-q", ".")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return true, nil // not ignored
	}
	return false, err
}

// addGit lists the repository whose working tree is the pinned handle dir,
// which the snapshot calls prefix.
func (l *treeListing) addGit(ctx context.Context, view *diskNames, dir *os.Root, prefix string, inputs inputSet, undeclared *[]string) error {
	out, err := gitOutput(ctx, dir, "ls-files", "-z", "-t", "--stage", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	withheld := withholding{}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if line == "" {
			continue
		}
		tag, name, _ := strings.Cut(line, " ")
		submodule := false
		if tag != "?" {
			var fields string
			fields, name, _ = strings.Cut(name, "\t")
			submodule = strings.HasPrefix(fields, "160000 ")
		}
		p := path.Join(prefix, name)
		if err := checkSnapshotPath(p); err != nil {
			// The withholding pass handles Git and cv state.
			if withheld.of(p) != nil {
				l.paths = append(l.paths, p)
				continue
			}
			return err
		}
		actual, entry, err := view.lookup(p)
		if err != nil {
			return err
		}
		if entry != nil {
			p = actual
		}
		if w := withheld.of(p); w != nil {
			l.paths = append(l.paths, p)
			continue
		}
		if strings.HasSuffix(name, "/") {
			// git lists an untracked repository as one name and does not
			// look inside, so neither do we.
			l.withheld = append(l.withheld, Withheld{Path: p, Reason: "a separate git repository, not a submodule"})
			continue
		}
		if entry != nil && entry.IsDir() {
			if submodule {
				if _, err := view.root.Lstat(path.Join(p, ".git")); err == nil {
					sub, err := openDirPath(view.root, p)
					if err != nil {
						return fmt.Errorf("reading %q: %w", p, err)
					}
					err = l.addGit(ctx, view, sub, p, inputs, undeclared)
					sub.Close()
					if err != nil {
						return err
					}
					continue
				} else if !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
		} else if entry != nil {
			if tag == "?" && !inputs.match(p) {
				*undeclared = append(*undeclared, p)
			} else {
				l.paths = append(l.paths, p)
			}
			continue
		}
		if submodule {
			l.withheld = append(l.withheld, Withheld{Path: p, Reason: "submodule not checked out"})
		}
	}
	if len(inputs.patterns) > len(inputs.literals) {
		ignored, err := gitOutput(ctx, dir, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
		if err != nil {
			return err
		}
		for name := range strings.SplitSeq(strings.TrimSuffix(string(ignored), "\x00"), "\x00") {
			if name == "" {
				continue
			}
			p := path.Join(prefix, name)
			if !inputs.match(p) && !(strings.HasSuffix(name, "/") && inputs.below(p)) {
				continue
			}
			if err := checkSnapshotPath(p); err != nil {
				continue // git and cv internals are withheld by the normal path classification
			}
			l.withheld = append(l.withheld, Withheld{Path: p, Reason: "ignored by git", Input: true})
		}
	}
	return nil
}

// addDeclared lists what the declared inputs match in a tree that no
// repository describes, and looks nowhere they cannot match.
func (l *treeListing) addDeclared(root *os.Root, inputs inputSet) error {
	withheld := withholding{}
	enter := func(rel string) bool {
		if !inputs.below(rel) {
			return false
		}
		if w := withheld.of(rel); w != nil {
			l.withheld = append(l.withheld, *w)
			return false
		}
		return true
	}
	return walkPinned(root, "", enter, func(rel string, sub *os.Root) (bool, error) {
		if sub == nil {
			if inputs.match(rel) {
				l.paths = append(l.paths, rel)
			}
			return false, nil
		}
		if _, err := sub.Lstat(".git"); err == nil {
			l.withheld = append(l.withheld, Withheld{Path: rel, Reason: "a separate git repository, not a submodule"})
			return false, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
		return true, nil
	})
}

// gitOutput runs git in the directory dir holds. git takes a path and would
// follow a link put there since, so the shell that starts it first checks
// that the device and inode it arrived at match the held directory.
func gitOutput(ctx context.Context, dir *os.Root, args ...string) ([]byte, error) {
	info, err := dir.Stat(".")
	if err != nil {
		return nil, err
	}
	held, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, fmt.Errorf("%s has no inode", dir.Name())
	}
	argv := args
	// A submodule's configuration names its working tree by path.
	if _, err := dir.Lstat(".git"); err == nil {
		argv = append([]string{"--work-tree=."}, args...)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if snapshotHooks.git != nil {
		snapshotHooks.git(dir.Name())
	}
	identity := "stat -c %d:%i ." // GNU and busybox
	switch runtime.GOOS {
	case "darwin", "freebsd", "netbsd", "openbsd", "dragonfly":
		identity = "/usr/bin/stat -f %d:%i ." // a GNU stat on PATH reads -f otherwise
	}
	script := `at=$(` + identity + `) || exit 98; [ "$at" = "$1" ] || exit 97; shift; exec git "$@"`
	// The script's shell is the guard shell in a guarded job: git is
	// found on the submitted PATH (guard.go).
	shell := "/bin/sh"
	if guardShell != "" {
		shell = guardShell
	}
	cmd := exec.CommandContext(ctx, shell, append([]string{"-c", script, "cv-git", fmt.Sprintf("%d:%d", held.Dev, held.Ino)}, argv...)...)
	cmd.Dir = dir.Name()
	cmd.Env = gitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 97 {
		return nil, fmt.Errorf("%s %w", dir.Name(), errNotPinned)
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// gitEnv is the environment without the variables that point git at a
// particular repository. git sets them for its hooks, and hooks run cv.
func gitEnv() []string {
	keep := []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_EXEC_PATH", "GIT_CEILING_DIRECTORIES"}
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return strings.HasPrefix(name, "GIT_") && !slices.Contains(keep, name)
	})
	return append(env, "GIT_OPTIONAL_LOCKS=0")
}

// --- what each file holds ---

// SnapshotCache remembers the hash of each file of one directory, so a
// snapshot of an unchanged tree reads no file content. It is kept in a file
// because each job is its own process.
//
// It is stricter than HashCache, whose (mtime, size) key misses an edit
// that restores both (cp -p, tar, touch -r). Locally that costs a rebuild
// not done; here it would send the wrong bytes and vouch for them.
type SnapshotCache struct {
	mu        sync.Mutex
	dir       string
	files     map[string]hashedFile
	workspace bool // the workspace may cache digests without classifying credentials
	savedPath string
	savedInfo fs.FileInfo
}

type fileID struct {
	Device uint64 `json:"dev"`
	Inode  uint64 `json:"ino"`
}

// hashedFile is a file's stat when its content had this hash.
type hashedFile struct {
	ID      fileID    `json:"id"`
	Changed time.Time `json:"c"`
	MTime   time.Time `json:"m"`
	Size    int64     `json:"s"`
	SHA256  string    `json:"h"`
	Class   string    `json:"class"`
}

func (f hashedFile) sameStat(g hashedFile) bool {
	return f.ID == g.ID && f.Size == g.Size && f.Changed.Equal(g.Changed) && f.MTime.Equal(g.MTime)
}

const (
	classOrdinary   = "ordinary-v2"
	classPrivateKey = "private-key-v2"
)

type snapshotCacheFile struct {
	Dir   string                `json:"dir"`
	Files map[string]hashedFile `json:"files"`
}

// LoadSnapshotCache reads a saved cache. One that is missing or damaged is
// empty: the next snapshot reads every file.
func LoadSnapshotCache(file string) *SnapshotCache {
	var saved snapshotCacheFile
	f, err := os.Open(file)
	if err != nil {
		return &SnapshotCache{}
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return &SnapshotCache{}
	}
	data, err := io.ReadAll(f)
	if err != nil || json.Unmarshal(data, &saved) != nil {
		return &SnapshotCache{}
	}
	return &SnapshotCache{dir: saved.Dir, files: saved.Files, savedPath: file, savedInfo: info}
}

// Save writes the cache to file.
func (c *SnapshotCache) Save(file string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.savedInfo != nil && c.savedPath == file {
		if info, err := os.Stat(file); err == nil {
			before, ok := statOf(c.savedInfo)
			if after, _ := statOf(info); ok && before.sameStat(after) {
				return nil
			}
		}
	}
	data, err := json.Marshal(snapshotCacheFile{c.dir, c.files})
	if err != nil {
		return err
	}
	return writeFileAtomic(file, data)
}

func writeFileAtomic(file string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(file), filepath.Base(file)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), file)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

type diskState int

const (
	absent    diskState = iota // no such file, or a directory is there
	onDisk                     // entry describes it
	otherKind                  // a socket, a device
)

type diskFile struct {
	state      diskState
	entry      SnapshotEntry
	info       fs.FileInfo
	privateKey bool
}

// eachParallel calls do for each item, a few at a time, and returns the
// first error. A few: this runs beside the work it is for.
func eachParallel(ctx context.Context, items []string, do func(string) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	next := make(chan string)
	var wg sync.WaitGroup
	for range min(4, runtime.NumCPU()) {
		wg.Go(func() {
			for item := range next {
				if err := do(item); err != nil {
					cancel(err)
				}
			}
		})
	}
send:
	for _, item := range items {
		select {
		case next <- item:
		case <-ctx.Done():
			break send
		}
	}
	close(next)
	wg.Wait()
	return context.Cause(ctx)
}

// readRoot describes each exact name under the root, hashing those the
// cache does not know, and leaves the cache holding exactly them.
func (c *SnapshotCache) readRoot(ctx context.Context, view *diskNames, names []string) (map[string]diskFile, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	root := view.root
	dir := root.Name()
	if c.dir != dir {
		c.dir, c.files = dir, nil
		c.savedInfo = nil
	}
	known := make(map[string]hashedFile, len(names))
	found := make(map[string]diskFile, len(names))
	byDirectory := map[string][]string{}
	for _, p := range names {
		// A file below a symlink is not in this tree, though its path
		// opens: a tracked directory may have been replaced by a link.
		actual, entry, err := view.lookup(p)
		if err != nil {
			return nil, err
		}
		if actual == p && !entry.IsDir() {
			dir := path.Dir(p)
			byDirectory[dir] = append(byDirectory[dir], p)
		}
	}

	var mu sync.Mutex
	err := eachParallel(ctx, slices.Sorted(maps.Keys(byDirectory)), func(dir string) error {
		// Pin the directory once, and take each name from the handle:
		// what was listed may be a link by now.
		files, err := openDirPath(root, dir)
		if err != nil {
			return fmt.Errorf("reading %q: %w", dir, err)
		}
		defer files.Close()
		for _, p := range byDirectory[dir] {
			if err := ctx.Err(); err != nil {
				return err
			}
			f, h, err := c.readFile(files, p)
			if err != nil {
				return err
			}
			mu.Lock()
			found[p] = f
			if h.SHA256 != "" {
				known[p] = h
			}
			mu.Unlock()
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if c.savedInfo != nil && !maps.Equal(c.files, known) {
		c.savedInfo = nil
	}
	c.files = known
	return found, nil
}

// diskNames resolves a spelling as the volume sees it, listing each
// directory from a pinned handle. ReadDir supplies exact spellings and entry
// types in bulk. It is a cache: whoever reads or changes a file pins its
// directory again.
type diskNames struct {
	root *os.Root
	dirs map[string]map[string]fs.DirEntry
}

func (r *diskNames) children(dir string) (map[string]fs.DirEntry, error) {
	if entries, ok := r.dirs[dir]; ok {
		return entries, nil
	}
	held, err := openDirPath(r.root, dir)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", dir, err)
	}
	defer held.Close()
	list, err := fs.ReadDir(held.FS(), ".")
	if err != nil {
		return nil, err
	}
	entries := make(map[string]fs.DirEntry, len(list))
	for _, entry := range list {
		entries[entry.Name()] = entry
	}
	if r.dirs == nil {
		r.dirs = map[string]map[string]fs.DirEntry{}
	}
	r.dirs[dir] = entries
	return entries, nil
}

func (r *diskNames) lookup(p string) (string, fs.DirEntry, error) {
	if p == "." {
		return ".", nil, nil
	}
	parent := path.Dir(p)
	dir, ancestor, err := r.lookup(parent)
	if err != nil || (parent != "." && (ancestor == nil || !ancestor.IsDir())) {
		return "", nil, err
	}
	entries, err := r.children(dir)
	if err != nil {
		return "", nil, err
	}
	name := path.Base(p)
	if entry := entries[name]; entry != nil {
		return path.Join(dir, name), entry, nil
	}
	info, err := r.root.Lstat(path.Join(dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var match fs.DirEntry
	for _, entry := range entries {
		// Only aliases need a stat per candidate. On case-sensitive
		// volumes, the lookup above normally ends with ENOENT.
		other, err := r.root.Lstat(path.Join(dir, entry.Name()))
		if err != nil {
			return "", nil, err
		}
		if os.SameFile(info, other) {
			if match != nil {
				return "", nil, fmt.Errorf("%q has ambiguous on-disk spelling", p)
			}
			match = entry
		}
	}
	if match == nil {
		return "", nil, fmt.Errorf("%q changed while its spelling was resolved", p)
	}
	return path.Join(dir, match.Name()), match, nil
}

// A file system stamps a write with a clock that ticks, so a second write
// in the same tick leaves the change time as it was. A file is hashed only
// once its last change is this far behind, so any later write is visible.
const (
	fineTick   = 20 * time.Millisecond // Linux ticks at up to 10 ms
	coarseTick = 2 * time.Second       // file systems that keep whole seconds
)

func settled(changed time.Time) (wait time.Duration, ok bool) {
	tick := fineTick
	if changed.Nanosecond() == 0 {
		tick = coarseTick
	}
	age := time.Since(changed.Round(0))
	if age < -tick {
		return 0, false // stamped in the future: waiting will not help
	}
	return max(0, tick-age), true
}

// snapshotHashed, when set by a test, is called after a file's bytes are
// read and before the file is stat-ed again.
var (
	snapshotHashed   func(file string)
	snapshotHashedMu sync.Mutex
)

func (c *SnapshotCache) readFile(root *os.Root, rel string) (diskFile, hashedFile, error) {
	name := path.Base(rel)
	for range 10 {
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return diskFile{}, hashedFile{}, nil
		}
		if err != nil {
			return diskFile{}, hashedFile{}, err
		}
		switch {
		case info.IsDir():
			return diskFile{}, hashedFile{}, nil
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := root.Readlink(name)
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
				continue // replaced since the stat
			}
			if err != nil {
				return diskFile{}, hashedFile{}, err
			}
			if !utf8.ValidString(target) {
				return diskFile{}, hashedFile{}, fmt.Errorf("symlink %q target is not UTF-8", rel)
			}
			return diskFile{state: onDisk, entry: linkEntry(rel, target), info: info}, hashedFile{}, nil
		case !info.Mode().IsRegular():
			return diskFile{state: otherKind}, hashedFile{}, nil
		}

		stat, keep := statOf(info)
		if keep {
			if old, ok := c.files[rel]; ok && old.sameStat(stat) && validDigest(old.SHA256) && (c.workspace || old.Class == classOrdinary || old.Class == classPrivateKey) {
				return diskFile{onDisk, fileEntry(rel, info, old.SHA256), info, old.Class == classPrivateKey}, old, nil
			}
			var wait time.Duration
			wait, keep = settled(stat.Changed)
			time.Sleep(wait)
		}
		sum, n, privateKey, after, err := hashOpenFile(root, name)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, errNotRegular) {
			continue
		}
		if err != nil {
			return diskFile{}, hashedFile{}, err
		}
		current, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return diskFile{}, hashedFile{}, err
		}
		if now, _ := statOf(current); !os.SameFile(info, after) || !os.SameFile(after, current) || !now.sameStat(stat) || n != stat.Size || current.Mode() != info.Mode() {
			continue
		}
		f := diskFile{onDisk, fileEntry(rel, info, sum), info, privateKey}
		if !keep {
			return f, hashedFile{}, nil
		}
		stat.SHA256 = sum
		stat.Class = classOrdinary
		if privateKey {
			stat.Class = classPrivateKey
		}
		return f, stat, nil
	}
	return diskFile{}, hashedFile{}, fmt.Errorf("%q kept changing while it was read; ignore it in git, or try again when it is still", rel)
}

func statOf(info fs.FileInfo) (hashedFile, bool) {
	id, changed, ok := inodeChange(info)
	return hashedFile{ID: id, Changed: changed, MTime: info.ModTime(), Size: info.Size()}, ok
}

func fileEntry(rel string, info fs.FileInfo, sum string) SnapshotEntry {
	return SnapshotEntry{Path: rel, Type: EntryFile, Exec: info.Mode()&0o100 != 0, Size: info.Size(), SHA256: sum}
}

func linkEntry(rel, target string) SnapshotEntry {
	return SnapshotEntry{Path: rel, Type: EntrySymlink, Size: int64(len(target)), SHA256: hashString(target), Target: target}
}

func hashOpenFile(root *os.Root, rel string) (sum string, n int64, privateKey bool, after fs.FileInfo, err error) {
	f, _, err := openRegular(root, rel)
	if err != nil {
		return "", 0, false, nil, err
	}
	defer f.Close()
	h := sha256.New()
	scan := keyHeaderScan{}
	if n, err = io.Copy(io.MultiWriter(h, &scan), f); err != nil {
		return "", 0, false, nil, err
	}
	snapshotHashedMu.Lock()
	if snapshotHashed != nil {
		snapshotHashed(filepath.Join(root.Name(), filepath.FromSlash(rel)))
	}
	snapshotHashedMu.Unlock()
	after, err = f.Stat()
	return hex.EncodeToString(h.Sum(nil)), n, scan.private(), after, err
}

// keyHeaderScan decides, while a file is hashed, whether it is a private key:
// one whose content starts with a key's header line. In a PEM bundle or a
// JSON document the key can come later, so those are searched throughout.
// Anything else that quotes a header, such as source with a test key in it,
// is not a key file. It carries only the start of the content and the last
// possible header prefix across writes.
type keyHeaderScan struct {
	head  [128]byte // from the first byte that is not space or a byte order mark
	headN int
	tail  [128]byte
	n     int
	found bool // a header line anywhere
}

func (s *keyHeaderScan) private() bool {
	head := s.head[:s.headN]
	line := head
	if i := bytes.IndexAny(head, "\r\n"); i >= 0 {
		line = head[:i]
	}
	switch {
	case bytes.HasPrefix(line, keyHeaderStart):
		return s.found // the first line's own, or a later one in the bundle
	case bytes.HasPrefix(head, []byte("{")):
		return s.found
	case bytes.HasPrefix(line, []byte("---- BEGIN SSH2 ")):
		return bytes.Contains(line, keyHeaderEnd)
	}
	return bytes.HasPrefix(line, []byte("PuTTY-User-Key-File-"))
}

var keyHeaderStart = []byte("-----" + "BEGIN ")
var keyHeaderEnd = []byte("PRIVATE KEY")

func (s *keyHeaderScan) Write(p []byte) (int, error) {
	start := p
	if s.headN == 0 {
		start = bytes.TrimLeft(p, " \t\r\n\ufeff")
	}
	s.headN += copy(s.head[s.headN:], start)
	if s.found {
		return len(p), nil
	}
	// Check the overlap without copying the rest of the hash buffer.
	var overlap [256]byte
	n := copy(overlap[:], s.tail[:s.n])
	n += copy(overlap[n:], p[:min(len(p), len(s.tail))])
	s.found = hasKeyHeader(overlap[:n]) || hasKeyHeader(p)
	if len(p) >= len(s.tail) {
		s.n = copy(s.tail[:], p[len(p)-len(s.tail):])
	} else {
		s.n = copy(s.tail[:], overlap[max(0, n-len(s.tail)):n])
	}
	return len(p), nil
}

func hasKeyHeader(p []byte) bool {
	for {
		_, rest, ok := bytes.Cut(p, keyHeaderStart)
		if !ok {
			return false
		}
		label, _, closed := bytes.Cut(rest[:min(len(rest), 96)], []byte("-----"))
		if closed && !bytes.ContainsAny(label, "\r\n") &&
			(bytes.HasSuffix(label, keyHeaderEnd) || bytes.Equal(label, []byte("PGP PRIVATE KEY BLOCK"))) {
			return true
		}
		p = rest
	}
}
