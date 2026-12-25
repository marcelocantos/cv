// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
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
	"path"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"
)

// Workspace is a persistent copy of a project's tree that Sync brings from
// one snapshot to the next. What a build leaves in it stays.
//
// One Sync at a time, and nothing else may write to it meanwhile: whoever
// runs work in a workspace holds it for the whole run.
type Workspace struct {
	dir       string
	statePath string
	state     workspaceState
	cache     SnapshotCache
}

// workspaceState is the workspace's record. It lives outside the
// directory, where a recipe that cleans up does not find it.
type workspaceState struct {
	Dir   string                `json:"dir"`
	Root  string                `json:"root"`  // the snapshot the directory was brought to; "" while a sync is under way
	Paths []string              `json:"paths"` // every path a snapshot put here, so a later one can take it away
	Files map[string]hashedFile `json:"files"`
}

// syncDir holds fetched content until all of it is there. It is inside the
// workspace so a rename moves a file into place, and under .cv, which no
// snapshot can name.
const syncDir = stateDir + "/sync"

// OpenWorkspace opens the workspace at dir, whose record is the file
// statePath, or makes one. It refuses a directory that already holds files
// and has no record: Sync deletes and overwrites, and those files are
// somebody's.
func OpenWorkspace(dir, statePath string) (*Workspace, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if statePath, err = filepath.Abs(statePath); err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(dir, statePath); err == nil && filepath.IsLocal(rel) {
		return nil, fmt.Errorf("workspace %s: its record %s must be outside it", dir, statePath)
	}
	ws := &Workspace{dir: dir, statePath: statePath}
	data, err := os.ReadFile(statePath)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &ws.state); err != nil || ws.state.Dir != dir {
			return nil, fmt.Errorf("workspace %s: %s is not its record (%v); delete both to start again", dir, statePath, err)
		}
	case errors.Is(err, fs.ErrNotExist):
		left, err := os.ReadDir(dir)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if len(left) > 0 {
			return nil, fmt.Errorf("workspace %s: the directory holds files that no record at %s accounts for", dir, statePath)
		}
		ws.state.Dir = dir
	default:
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if len(data) == 0 {
		if err := ws.save(); err != nil {
			return nil, err
		}
	}
	ws.cache = SnapshotCache{dir: dir, files: ws.state.Files}
	return ws, nil
}

// Dir is the workspace's directory.
func (ws *Workspace) Dir() string { return ws.dir }

// Root is the root hash of the snapshot the workspace was last brought to,
// or "" if it has none or the last Sync did not finish.
func (ws *Workspace) Root() string { return ws.state.Root }

func (ws *Workspace) save() error {
	data, err := json.Marshal(&ws.state)
	if err != nil {
		return err
	}
	return writeFileAtomic(ws.statePath, data)
}

// Blobs supplies file content by its SHA-256. It is asked once for all that
// is missing, so a source on another machine can send it as one stream.
type Blobs interface {
	// Fetch calls put with each content, in any order and from several
	// goroutines if it likes, and stops at the first error. What it
	// supplies is not trusted: put checks it against the hash.
	Fetch(ctx context.Context, sha256s []string, put func(sha256 string, content io.Reader) error) error
}

// ErrBlobMismatch reports content that is not what the snapshot names. When
// the blobs come from a live tree it usually means a file was edited after
// the snapshot was taken, and a new snapshot will do.
var ErrBlobMismatch = errors.New("content does not match the snapshot")

type treeBlobs struct {
	dir    string
	byHash map[string]string
}

// TreeBlobs reads the snapshot's content from the tree it was taken of.
func (s *Snapshot) TreeBlobs(dir string) Blobs {
	b := treeBlobs{dir, make(map[string]string, len(s.Entries))}
	for _, e := range s.Entries {
		if e.Type == EntryFile {
			b.byHash[e.SHA256] = e.Path
		}
	}
	return b
}

func (b treeBlobs) Fetch(ctx context.Context, sha256s []string, put func(string, io.Reader) error) error {
	return eachParallel(ctx, sha256s, func(h string) error {
		p, ok := b.byHash[h]
		if !ok {
			return fmt.Errorf("the snapshot has no content %s", h)
		}
		f, err := openRegular(filepath.Join(b.dir, filepath.FromSlash(p)))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%w: %v", ErrBlobMismatch, err)
		}
		if err != nil {
			return err
		}
		defer f.Close()
		return put(h, f)
	})
}

// SyncArgs says what to bring a workspace to.
type SyncArgs struct {
	Snapshot *Snapshot
	Blobs    Blobs // asked only for content the workspace does not hold
}

// SyncStats says what a Sync did.
type SyncStats struct {
	Files        int   // in the snapshot
	Written      int   // files and links put in place
	FetchedFiles int   // distinct contents asked of Blobs
	FetchedBytes int64 // their size
	ModeChanged  int   // files whose executable bit alone changed
	Removed      int   // files of an earlier snapshot taken away
}

// Sync makes the workspace hold args.Snapshot. It writes what is new or
// different, removes what an earlier snapshot put there and this one lacks,
// and leaves every other file alone. Files already right keep their mtimes.
//
// It compares with the files on disk, not with the last manifest, because
// the work that ran since may have rewritten or deleted some of them.
//
// Nothing changes in the workspace until all content has arrived and been
// checked. If Sync fails while putting files in place, Root is "" and the
// next Sync repairs the workspace.
func (ws *Workspace) Sync(ctx context.Context, args *SyncArgs) (*SyncStats, error) {
	stats, err := ws.sync(ctx, args)
	if err != nil {
		return nil, fmt.Errorf("sync to %s: %w", ws.dir, err)
	}
	return stats, nil
}

func (ws *Workspace) sync(ctx context.Context, args *SyncArgs) (*SyncStats, error) {
	want := args.Snapshot
	if err := want.validate(); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(ws.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	// Look at every path this snapshot or an earlier one names.
	wanted := make(map[string]bool, len(want.Entries))
	names := slices.Clone(ws.state.Paths)
	for _, e := range want.Entries {
		wanted[e.Path] = true
		names = append(names, e.Path)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	have, err := ws.cache.read(ctx, ws.dir, names)
	if err != nil {
		return nil, err
	}

	// On a case-insensitive disk a file renamed from Foo to foo answers to
	// both names, and removing Foo would remove foo. A path that shares its
	// file with one to be removed is written afresh.
	remove := map[string]bool{}
	removedInode := map[uint64]bool{}
	for p, f := range have {
		if !wanted[p] && f.state != absent {
			remove[p] = true
			removedInode[f.inode] = true
		}
	}
	stats := &SyncStats{Files: len(want.Entries)}
	local := map[string]string{} // content already here, by hash
	for p, f := range have {
		if f.state == onDisk && f.entry.Type == EntryFile {
			local[f.entry.SHA256] = p
		}
	}
	var write, chmod []SnapshotEntry
	uses := map[string]int{}
	for _, e := range want.Entries {
		f := have[e.Path]
		sameContent := f.state == onDisk && f.entry.Type == e.Type && f.entry.SHA256 == e.SHA256
		switch {
		case !sameContent || removedInode[f.inode]:
			write = append(write, e)
			if e.Type == EntryFile {
				uses[e.SHA256]++
			}
		case f.entry.Exec != e.Exec:
			chmod = append(chmod, e)
		}
	}
	if err := ws.checkInTheWay(write, remove); err != nil {
		return nil, err
	}
	if len(write)+len(chmod)+len(remove) > 0 || ws.state.Root != want.RootHash {
		if err := ws.stage(ctx, root, args.Blobs, write, local, stats); err != nil {
			return nil, err
		}
		ws.state.Root, ws.state.Paths, ws.state.Files = "", names, ws.cache.files
		if err := ws.save(); err != nil {
			return nil, err
		}
		if err := ws.apply(ctx, root, write, chmod, remove, uses, stats); err != nil {
			return nil, err
		}
	}
	ws.state.Root, ws.state.Files = want.RootHash, ws.cache.files
	ws.state.Paths = slices.DeleteFunc(names, func(p string) bool { return !wanted[p] })
	return stats, ws.save()
}

// checkInTheWay refuses a sync that would have to delete a directory of
// build outputs to put a file in its place.
func (ws *Workspace) checkInTheWay(write []SnapshotEntry, remove map[string]bool) error {
	dirs := realDirs{root: ws.dir}
	for _, e := range write {
		if !dirs.holds(path.Dir(e.Path)) || !dirs.holds(e.Path) {
			continue
		}
		err := filepath.WalkDir(filepath.Join(ws.dir, filepath.FromSlash(e.Path)), func(full string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel(ws.dir, full)
			if err == nil && !remove[filepath.ToSlash(rel)] {
				err = fmt.Errorf("the snapshot has a file at %q, and %q, which no snapshot put there, is in the way; use a new workspace", e.Path, filepath.ToSlash(rel))
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// stage brings each content that write needs into syncDir, checked, from
// the workspace itself where it can (a file renamed or copied) and from
// blobs otherwise. Content left by a sync that stopped is used.
func (ws *Workspace) stage(ctx context.Context, root *os.Root, blobs Blobs, write []SnapshotEntry, local map[string]string, stats *SyncStats) error {
	// A recipe may have left anything at .cv, a link included.
	for _, d := range []string{stateDir, syncDir} {
		if info, err := root.Lstat(d); err == nil && !info.IsDir() {
			if err := root.Remove(d); err != nil {
				return err
			}
		}
	}
	_, err := root.Lstat(syncDir)
	resuming := err == nil
	if err := root.MkdirAll(syncDir, 0o755); err != nil {
		return err
	}
	now := time.Now()
	missing := map[string]SnapshotEntry{}
	for _, e := range write {
		if e.Type == EntryFile {
			missing[e.SHA256] = e
		}
	}
	for h, e := range missing {
		if err := ctx.Err(); err != nil {
			return err
		}
		if resuming && isContent(root, stagedName(h), e) {
			// It waited while an older tree may have been built. Its
			// mtime is when it became part of this one.
			if err := root.Chtimes(stagedName(h), now, now); err != nil {
				return err
			}
			delete(missing, h)
		} else if p, ok := local[h]; ok && copyInside(root, p, stagedName(h), e) == nil {
			delete(missing, h)
		}
	}
	if len(missing) == 0 {
		return nil
	}

	var mu sync.Mutex
	got := map[string]bool{}
	err = blobs.Fetch(ctx, slices.Sorted(maps.Keys(missing)), func(h string, r io.Reader) error {
		e, asked := missing[h]
		mu.Lock()
		again := got[h]
		got[h] = true
		mu.Unlock()
		if !asked || again {
			return fmt.Errorf("was sent content nobody asked for: %s", h)
		}
		if err := writeContent(root, stagedName(h), r, e); err != nil {
			return fmt.Errorf("fetching %q: %w", e.Path, err)
		}
		mu.Lock()
		defer mu.Unlock()
		stats.FetchedFiles++
		stats.FetchedBytes += e.Size
		return nil
	})
	if err != nil {
		return err
	}
	if stats.FetchedFiles != len(missing) {
		return fmt.Errorf("was sent %d of the %d contents asked for", stats.FetchedFiles, len(missing))
	}
	return nil
}

func stagedName(sha256 string) string { return syncDir + "/" + sha256 }

func isContent(root *os.Root, name string, e SnapshotEntry) bool {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	return copyContent(io.Discard, f, e) == nil
}

func copyInside(root *os.Root, from, to string, e SnapshotEntry) error {
	f, err := root.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeContent(root, to, f, e)
}

// writeContent writes r to the new file name, and keeps it only if it is the
// content e names. A crash can leave part of a file, which its hash gives
// away to the sync that resumes.
func writeContent(root *os.Root, name string, r io.Reader, e SnapshotEntry) error {
	open := func() (*os.File, error) {
		return root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	}
	f, err := open()
	if errors.Is(err, fs.ErrExist) {
		if err = root.Remove(name); err == nil {
			f, err = open()
		}
	}
	if err != nil {
		return err
	}
	err = copyContent(f, r, e)
	if err == nil {
		err = f.Chmod(0o644) // whatever the umask
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		root.Remove(name)
	}
	return err
}

// copyContent copies r to w, at most e.Size bytes of it, and fails if r is
// not the content e names.
func copyContent(w io.Writer, r io.Reader, e SnapshotEntry) error {
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, e.Size))
	if err != nil {
		return err
	}
	// One byte more than the manifest says is already wrong.
	if extra, _ := io.CopyN(io.Discard, r, 1); extra > 0 || n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
		return ErrBlobMismatch
	}
	return nil
}

func (ws *Workspace) apply(ctx context.Context, root *os.Root, write, chmod []SnapshotEntry, remove map[string]bool, uses map[string]int, stats *SyncStats) error {
	for p := range remove {
		if err := root.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		delete(ws.cache.files, p)
		stats.Removed++
	}
	for p := range remove {
		// Directories this empties go too. The first that is not empty
		// ends the climb.
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			if err := root.Remove(d); err != nil && !errors.Is(err, fs.ErrNotExist) {
				break
			}
		}
	}

	ready := map[string]bool{} // directories known to be there
	for _, e := range write {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := clearWay(root, e.Path, ready); err != nil {
			return err
		}
		tmp := syncDir + "/place.tmp"
		if e.Type == EntrySymlink {
			root.Remove(tmp)
			if err := root.Symlink(e.Target, tmp); err != nil {
				return err
			}
		} else {
			if uses[e.SHA256]--; uses[e.SHA256] == 0 {
				tmp = stagedName(e.SHA256)
			} else if err := copyInside(root, stagedName(e.SHA256), tmp, e); err != nil {
				return err
			}
			if e.Exec {
				if err := root.Chmod(tmp, 0o755); err != nil {
					return err
				}
			}
		}
		if err := root.Rename(tmp, e.Path); err != nil {
			return err
		}
		stats.Written++
	}
	for _, e := range chmod {
		mode := fs.FileMode(0o644)
		if e.Exec {
			mode = 0o755
		}
		if err := root.Chmod(e.Path, mode); err != nil {
			return err
		}
		stats.ModeChanged++
	}
	if err := root.RemoveAll(syncDir); err != nil {
		return err
	}
	return ws.remember(root, append(write, chmod...))
}

// clearWay makes p's parents real directories and removes an empty
// directory at p itself. A link or file where a directory belongs is
// replaced, never followed. ready holds the directories already seen to.
func clearWay(root *os.Root, p string, ready map[string]bool) error {
	dir := path.Dir(p)
	if dir != "." && !ready[dir] {
		for i := range len(dir) + 1 {
			if i < len(dir) && dir[i] != '/' {
				continue
			}
			info, err := root.Lstat(dir[:i])
			if errors.Is(err, fs.ErrNotExist) {
				break
			}
			if err != nil {
				return err
			}
			if !info.IsDir() {
				if err := root.Remove(dir[:i]); err != nil {
					return err
				}
				break
			}
		}
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		ready[dir] = true
	}
	info, err := root.Lstat(p)
	if err != nil || !info.IsDir() {
		return nil
	}
	return removeEmptyDirs(root, p)
}

// removeEmptyDirs removes a directory that holds nothing but directories.
// Unlike RemoveAll it cannot delete a file.
func removeEmptyDirs(root *os.Root, dir string) error {
	f, err := root.Open(dir)
	if err != nil {
		return err
	}
	entries, err := f.ReadDir(-1)
	f.Close()
	if err != nil {
		return err
	}
	for _, d := range entries {
		if d.IsDir() {
			if err := removeEmptyDirs(root, dir+"/"+d.Name()); err != nil {
				return err
			}
		}
	}
	return root.Remove(dir)
}

// remember records the stat of files just written, whose content is known,
// so the next Sync need not read them back.
func (ws *Workspace) remember(root *os.Root, entries []SnapshotEntry) error {
	time.Sleep(fineTick)
	files := ws.cache.files
	for _, e := range entries {
		delete(files, e.Path)
		if e.Type != EntryFile {
			continue
		}
		info, err := root.Lstat(e.Path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Size() != e.Size {
			return fmt.Errorf("%q changed as it was put in place; something else is writing to the workspace", e.Path)
		}
		stat, ok := statOf(info)
		if wait, still := settled(stat.Changed); ok && still && wait == 0 {
			stat.SHA256 = e.SHA256
			files[e.Path] = stat
		}
	}
	return nil
}
