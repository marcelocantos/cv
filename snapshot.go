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

// Withheld is something in the tree that the snapshot leaves out, other
// than files git ignores.
type Withheld struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Snapshot is a manifest of a working tree.
type Snapshot struct {
	RootHash string          `json:"root"`    // SHA-256 over Entries
	Entries  []SnapshotEntry `json:"entries"` // sorted by Path
	Withheld []Withheld      `json:"withheld,omitempty"`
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
}

var credentialPaths = []string{".config/gcloud", ".docker/config.json", ".kube/config", ".config/gh/hosts.yml", ".cargo/credentials*"}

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
		return &Withheld{p, "never sent"}
	}
	name = strings.ToLower(name)
	for _, pattern := range credentialNames {
		if ok, _ := path.Match(pattern, name); ok {
			return &Withheld{p, "looks like a credential (" + pattern + ")"}
		}
	}
	for tail := strings.ToLower(p); strings.Contains(tail, "/"); {
		for _, pattern := range credentialPaths {
			ok, _ := path.Match(pattern, tail)
			if ok {
				return &Withheld{p, "looks like a credential (" + pattern + ")"}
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
}

// TakeSnapshot lists the working tree at args.Dir and hashes each file.
// Under git that is the tracked files plus the untracked files git does not
// ignore, submodules included, as they are on disk. A standalone tree
// excludes nested repositories. Both modes apply the withholding rules.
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
	listing, err := listTree(ctx, &view)
	if err != nil {
		return nil, fmt.Errorf("snapshot of %s: %w", dir, err)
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
				s.Withheld = append(s.Withheld, Withheld{p, "contains a private-key header"})
			} else {
				s.Entries = append(s.Entries, f.entry)
			}
		case otherKind:
			s.Withheld = append(s.Withheld, Withheld{p, "not a file, a directory or a symlink"})
		}
	}
	slices.SortFunc(s.Withheld, func(a, b Withheld) int { return strings.Compare(a.Path, b.Path) })
	s.RootHash = s.computeRoot()
	if timing != nil {
		timing.manifest = time.Since(start)
	}
	return s, nil
}

// --- which files ---

type treeListing struct {
	paths    []string
	withheld []Withheld
}

func listTree(ctx context.Context, view *diskNames) (*treeListing, error) {
	l := &treeListing{}
	dir := view.root.Name()
	inGit, err := gitOwns(ctx, dir)
	if err != nil {
		return nil, err
	}
	if inGit {
		return l, l.addGit(ctx, view, "")
	}
	return l, l.addAll(dir)
}

// gitOwns reports whether a repository's rules decide which files of dir
// count. Once a repository is found, git's failing is an error: the
// alternative, every file, would include the ignored ones.
func gitOwns(ctx context.Context, dir string) (bool, error) {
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
	out, err := gitOutput(ctx, dir, "ls-files", "-z")
	if err != nil {
		return false, err
	}
	if len(out) > 0 {
		return true, nil
	}
	_, err = gitOutput(ctx, dir, "check-ignore", "-q", ".")
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 {
		return true, nil // not ignored
	}
	return false, err
}

func (l *treeListing) addGit(ctx context.Context, view *diskNames, prefix string) error {
	dir := filepath.Join(view.root.Name(), filepath.FromSlash(prefix))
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
			l.withheld = append(l.withheld, Withheld{p, "a separate git repository, not a submodule"})
			continue
		}
		if entry != nil && entry.IsDir() {
			if submodule {
				if _, err := view.root.Lstat(path.Join(p, ".git")); err == nil {
					if err := l.addGit(ctx, view, p); err != nil {
						return err
					}
					continue
				} else if !errors.Is(err, fs.ErrNotExist) {
					return err
				}
			}
		} else if entry != nil {
			l.paths = append(l.paths, p)
			continue
		}
		if submodule {
			l.withheld = append(l.withheld, Withheld{p, "submodule not checked out"})
		}
	}
	return nil
}

func (l *treeListing) addAll(dir string) error {
	withheld := withholding{}
	return filepath.WalkDir(dir, func(full string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if full == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, full)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !d.IsDir() {
			l.paths = append(l.paths, rel)
			return nil
		}
		if w := withheld.of(rel); w != nil {
			l.withheld = append(l.withheld, *w)
			return filepath.SkipDir
		}
		if _, err := os.Lstat(filepath.Join(full, ".git")); err == nil {
			l.withheld = append(l.withheld, Withheld{rel, "a separate git repository, not a submodule"})
			return filepath.SkipDir
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
}

func gitOutput(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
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
		// Pin the directory once. Lstat on a deep path inside an os.Root
		// otherwise opens every ancestor again for each file.
		files, err := root.OpenRoot(dir)
		if err != nil {
			return err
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

// diskNames resolves a spelling as the volume sees it, with no traversal
// through symlinks. ReadDir supplies exact spellings and entry types in bulk.
type diskNames struct {
	root *os.Root
	dirs map[string]map[string]fs.DirEntry
}

func (r *diskNames) children(dir string) (map[string]fs.DirEntry, error) {
	if entries, ok := r.dirs[dir]; ok {
		return entries, nil
	}
	list, err := fs.ReadDir(r.root.FS(), dir)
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
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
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
	f, err := root.OpenFile(rel, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", 0, false, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", 0, false, nil, err
	}
	if !info.Mode().IsRegular() {
		return "", 0, false, nil, fmt.Errorf("%q is no longer a regular file", rel)
	}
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
