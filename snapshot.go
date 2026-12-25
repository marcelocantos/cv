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
	for i, e := range s.Entries {
		if err := checkSnapshotPath(e.Path); err != nil {
			return err
		}
		if e.Type != EntryFile && e.Type != EntrySymlink {
			return fmt.Errorf("snapshot: %q has unknown type %q", e.Path, e.Type)
		}
		if !validDigest(e.SHA256) || e.Size < 0 {
			return fmt.Errorf("snapshot: %q has a malformed hash or size", e.Path)
		}
		if e.Type == EntrySymlink && (e.Target == "" || strings.ContainsRune(e.Target, 0) || hashString(e.Target) != e.SHA256) {
			return fmt.Errorf("snapshot: symlink %q does not match its hash", e.Path)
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
	".env*", "*.pem", "*.key", "*.p12", "*.keystore", ".netrc", ".npmrc", "id_*", "credentials*.json",
	// Of the same kind as the design's list.
	"*.p8", "*.pfx", "*.jks", "_netrc", ".pypirc", ".git-credentials", ".ssh", ".aws", ".gnupg",
}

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
	return nil
}

// SnapshotArgs says what to take a snapshot of.
type SnapshotArgs struct {
	Dir   string         // the project root
	Cache *SnapshotCache // hashes from the previous snapshot of Dir; nil hashes every file
}

// TakeSnapshot lists the working tree at args.Dir and hashes each file.
// Under git that is the tracked files plus the untracked files git does not
// ignore, submodules included, as they are on disk. With no git it is every
// file.
//
// Each entry is exact: a file that changes while it is read is read again.
// The files are not all read at one instant, so an edit made meanwhile to
// two files can be half in the snapshot, as it can be in a local build.
func TakeSnapshot(ctx context.Context, args *SnapshotArgs) (*Snapshot, error) {
	dir, err := filepath.Abs(args.Dir)
	if err != nil {
		return nil, err
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	listing, err := listTree(ctx, dir)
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

	cache := args.Cache
	if cache == nil {
		cache = &SnapshotCache{}
	}
	found, err := cache.read(ctx, dir, names)
	if err != nil {
		return nil, fmt.Errorf("snapshot of %s: %w", dir, err)
	}
	for _, p := range names {
		switch f := found[p]; f.state {
		case onDisk:
			s.Entries = append(s.Entries, f.entry)
		case otherKind:
			s.Withheld = append(s.Withheld, Withheld{p, "not a file, a directory or a symlink"})
		}
	}
	slices.SortFunc(s.Withheld, func(a, b Withheld) int { return strings.Compare(a.Path, b.Path) })
	s.RootHash = s.computeRoot()
	return s, nil
}

// --- which files ---

type treeListing struct {
	paths    []string
	withheld []Withheld
}

func listTree(ctx context.Context, dir string) (*treeListing, error) {
	l := &treeListing{}
	inGit, err := gitOwns(ctx, dir)
	if err != nil {
		return nil, err
	}
	if inGit {
		return l, l.addGit(ctx, dir, "")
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

func (l *treeListing) addGit(ctx context.Context, root, prefix string) error {
	dir := filepath.Join(root, filepath.FromSlash(prefix))
	out, err := gitOutput(ctx, dir, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	var dirs []string
	for name := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if name == "" {
			continue
		}
		p := path.Join(prefix, name)
		if strings.HasSuffix(name, "/") {
			// git lists an untracked repository as one name and does not
			// look inside, so neither do we.
			l.withheld = append(l.withheld, Withheld{p, "a separate git repository, not a submodule"})
			continue
		}
		if info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(p))); err == nil && info.IsDir() {
			dirs = append(dirs, p)
			continue
		}
		l.paths = append(l.paths, p)
	}
	for _, p := range dirs {
		// A tracked path that is a directory is a submodule, or a file
		// that a directory has replaced, whose files git listed above.
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(p), ".git")); err == nil {
			if err := l.addGit(ctx, root, p); err != nil {
				return err
			}
		} else if !slices.ContainsFunc(l.paths, func(q string) bool { return strings.HasPrefix(q, p+"/") }) {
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
	mu    sync.Mutex
	dir   string
	files map[string]hashedFile
}

// hashedFile is a file's stat when its content had this hash.
type hashedFile struct {
	Inode   uint64    `json:"i"`
	Changed time.Time `json:"c"`
	MTime   time.Time `json:"m"`
	Size    int64     `json:"s"`
	SHA256  string    `json:"h"`
}

func (f hashedFile) sameStat(g hashedFile) bool {
	return f.Inode == g.Inode && f.Size == g.Size && f.Changed.Equal(g.Changed) && f.MTime.Equal(g.MTime)
}

type snapshotCacheFile struct {
	Dir   string                `json:"dir"`
	Files map[string]hashedFile `json:"files"`
}

// LoadSnapshotCache reads a saved cache. One that is missing or damaged is
// empty: the next snapshot reads every file.
func LoadSnapshotCache(file string) *SnapshotCache {
	var saved snapshotCacheFile
	data, err := os.ReadFile(file)
	if err != nil || json.Unmarshal(data, &saved) != nil {
		return &SnapshotCache{}
	}
	return &SnapshotCache{dir: saved.Dir, files: saved.Files}
}

// Save writes the cache to file.
func (c *SnapshotCache) Save(file string) error {
	c.mu.Lock()
	data, err := json.Marshal(snapshotCacheFile{c.dir, c.files})
	c.mu.Unlock()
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
	state diskState
	entry SnapshotEntry
	inode uint64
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

// read describes each named file under dir, hashing those the cache does
// not know, and leaves the cache holding exactly them.
func (c *SnapshotCache) read(ctx context.Context, dir string, names []string) (map[string]diskFile, error) {
	if c.dir != dir {
		c.dir, c.files = dir, nil
	}
	known := make(map[string]hashedFile, len(names))
	found := make(map[string]diskFile, len(names))
	dirs := realDirs{root: dir}
	var visible []string
	for _, p := range names {
		// A file below a symlink is not in this tree, though its path
		// opens: a tracked directory may have been replaced by a link.
		if dirs.holds(path.Dir(p)) {
			visible = append(visible, p)
		}
	}

	err := eachParallel(ctx, visible, func(p string) error {
		f, h, err := c.readFile(filepath.Join(dir, filepath.FromSlash(p)), p)
		if err != nil {
			return err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		found[p] = f
		if h.SHA256 != "" {
			known[p] = h
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	c.files = known
	return found, nil
}

// realDirs answers whether a path below root is reached through real
// directories only.
type realDirs struct {
	root string
	seen map[string]bool
}

func (r *realDirs) holds(p string) bool {
	if p == "." {
		return true
	}
	if ok, seen := r.seen[p]; seen {
		return ok
	}
	ok := r.holds(path.Dir(p))
	if ok {
		info, err := os.Lstat(filepath.Join(r.root, filepath.FromSlash(p)))
		ok = err == nil && info.IsDir()
	}
	if r.seen == nil {
		r.seen = map[string]bool{}
	}
	r.seen[p] = ok
	return ok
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

func (c *SnapshotCache) readFile(full, rel string) (diskFile, hashedFile, error) {
	for range 10 {
		info, err := os.Lstat(full)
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
			target, err := os.Readlink(full)
			if err != nil {
				continue // replaced since the stat
			}
			ino, _, _ := inodeChange(info)
			return diskFile{onDisk, linkEntry(rel, target), ino}, hashedFile{}, nil
		case !info.Mode().IsRegular():
			return diskFile{state: otherKind}, hashedFile{}, nil
		}

		stat, keep := statOf(info)
		if keep {
			if old, ok := c.files[rel]; ok && old.sameStat(stat) {
				return diskFile{onDisk, fileEntry(rel, info, old.SHA256), stat.Inode}, old, nil
			}
			var wait time.Duration
			wait, keep = settled(stat.Changed)
			time.Sleep(wait)
		}
		sum, n, after, err := hashOpenFile(full)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			continue
		}
		if err != nil {
			return diskFile{}, hashedFile{}, err
		}
		if now, _ := statOf(after); !now.sameStat(stat) || n != stat.Size || after.Mode() != info.Mode() {
			continue
		}
		f := diskFile{onDisk, fileEntry(rel, info, sum), stat.Inode}
		if !keep {
			return f, hashedFile{}, nil
		}
		stat.SHA256 = sum
		return f, stat, nil
	}
	return diskFile{}, hashedFile{}, fmt.Errorf("%q kept changing while it was read; ignore it in git, or try again when it is still", rel)
}

func statOf(info fs.FileInfo) (hashedFile, bool) {
	ino, changed, ok := inodeChange(info)
	return hashedFile{Inode: ino, Changed: changed, MTime: info.ModTime(), Size: info.Size()}, ok
}

func fileEntry(rel string, info fs.FileInfo, sum string) SnapshotEntry {
	return SnapshotEntry{Path: rel, Type: EntryFile, Exec: info.Mode()&0o100 != 0, Size: info.Size(), SHA256: sum}
}

func linkEntry(rel, target string) SnapshotEntry {
	return SnapshotEntry{Path: rel, Type: EntrySymlink, Size: int64(len(target)), SHA256: hashString(target), Target: target}
}

// openRegular opens a file without following a link or waiting on a pipe
// that took its place.
func openRegular(full string) (*os.File, error) {
	return os.OpenFile(full, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func hashOpenFile(full string) (sum string, n int64, after fs.FileInfo, err error) {
	f, err := openRegular(full)
	if err != nil {
		return "", 0, nil, err
	}
	defer f.Close()
	h := sha256.New()
	if n, err = io.Copy(h, f); err != nil {
		return "", 0, nil, err
	}
	snapshotHashedMu.Lock()
	if snapshotHashed != nil {
		snapshotHashed(full)
	}
	snapshotHashedMu.Unlock()
	after, err = f.Stat()
	return hex.EncodeToString(h.Sum(nil)), n, after, err
}
