// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"context"
	"crypto/rand"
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
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"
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
	record    fs.FileInfo
}

// workspaceState is the workspace's record. It lives outside the
// directory, where a recipe that cleans up does not find it.
type workspaceState struct {
	Dir      string                `json:"dir"`
	DirID    fileID                `json:"directory"`
	ParentID fileID                `json:"record_parent"`
	Root     string                `json:"root"`              // empty while an installation is under way
	Paths    []string              `json:"paths"`             // paths previously installed
	Pending  map[string]string     `json:"pending,omitempty"` // hard links to prepared files, owned only after the rename
	Files    map[string]hashedFile `json:"files"`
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
	dir, err := canonicalParent(dir)
	if err != nil {
		return nil, err
	}
	if statePath, err = canonicalParent(statePath); err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(dir, statePath); err == nil && filepath.IsLocal(rel) {
		return nil, fmt.Errorf("workspace %s: its record %s must be outside it", dir, statePath)
	}
	records, parentID, err := openWorkspaceDirectory(filepath.Dir(statePath))
	if err != nil {
		return nil, err
	}
	defer records.Close()
	name := filepath.Base(statePath)
	record, err := records.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	ws := &Workspace{dir: dir, statePath: statePath}
	if record != nil {
		defer record.Close()
		info, err := record.Stat()
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("workspace record %s must be a regular file", statePath)
		}
		if err := json.NewDecoder(record).Decode(&ws.state); err != nil {
			return nil, fmt.Errorf("reading workspace record %s: %w", statePath, err)
		}
		ws.record = info
	} else if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	root, dirID, err := openWorkspaceDirectory(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for p := filepath.Dir(statePath); ; p = filepath.Dir(p) {
		info, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if id, _, ok := inodeChange(info); ok && id == dirID {
			return nil, fmt.Errorf("workspace %s: its record %s must be outside it", dir, statePath)
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	if record == nil {
		left, err := fs.ReadDir(root.FS(), ".")
		if err != nil {
			return nil, err
		}
		if len(left) > 0 {
			return nil, fmt.Errorf("workspace %s holds files with no record at %s", dir, statePath)
		}
		ws.state = workspaceState{Dir: dir, DirID: dirID, ParentID: parentID}
		if err := ws.save(records); err != nil {
			return nil, err
		}
	} else if ws.state.DirID != dirID || ws.state.ParentID != parentID {
		return nil, fmt.Errorf("workspace %s and record %s have different directory identities; use a new workspace", dir, statePath)
	}
	for _, p := range ws.state.Paths {
		if err := checkSnapshotPath(p); err != nil {
			return nil, err
		}
	}
	for p, marker := range ws.state.Pending {
		if err := checkSnapshotPath(p); err != nil {
			return nil, err
		}
		if !strings.HasPrefix(marker, "owned-") || path.Base(marker) != marker {
			return nil, fmt.Errorf("invalid workspace recovery marker for %q", p)
		}
	}
	ws.cache = SnapshotCache{dir: dir, files: ws.state.Files, workspace: true}
	return ws, nil
}

func canonicalParent(name string) (string, error) {
	abs, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if errors.Is(err, fs.ErrNotExist) && filepath.Dir(abs) != abs {
		parent, err = canonicalParent(filepath.Dir(abs))
	}
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

func openWorkspaceDirectory(name string) (*os.Root, fileID, error) {
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, fileID{}, err
	}
	info, err := root.Stat(".")
	if err == nil {
		var named fs.FileInfo
		named, err = os.Lstat(name)
		id, _, ok := inodeChange(info)
		if err == nil && ok && named.IsDir() && os.SameFile(info, named) {
			return root, id, nil
		}
	}
	root.Close()
	if err != nil {
		return nil, fileID{}, err
	}
	return nil, fileID{}, fmt.Errorf("%s is not a real directory with a stable identity", name)
}

// Dir is the workspace's directory.
func (ws *Workspace) Dir() string { return ws.dir }

// Root is the root hash of the snapshot the workspace was last brought to,
// or "" if it has none or the last Sync did not finish.
func (ws *Workspace) Root() string { return ws.state.Root }

func (ws *Workspace) checkRecord(records *os.Root) error {
	info, err := records.Lstat(filepath.Base(ws.statePath))
	if ws.record == nil && errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil && ws.record != nil && info.Mode().IsRegular() && os.SameFile(info, ws.record) {
		return nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return fmt.Errorf("workspace record %s was replaced", ws.statePath)
}

func (ws *Workspace) save(records *os.Root) error {
	if err := ws.checkRecord(records); err != nil {
		return err
	}
	data, err := json.Marshal(&ws.state)
	if err != nil {
		return err
	}
	name := filepath.Base(ws.statePath)
	tmp := ".record-" + rand.Text()
	f, err := records.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer records.Remove(tmp)
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	var info fs.FileInfo
	if err == nil {
		info, err = f.Stat()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := records.Rename(tmp, name); err != nil {
		return err
	}
	ws.record = info
	return nil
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
	root, err := os.OpenRoot(b.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	return eachParallel(ctx, sha256s, func(h string) error {
		p, ok := b.byHash[h]
		if !ok {
			return fmt.Errorf("the snapshot has no content %s", h)
		}
		f, err := root.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%w: %v", ErrBlobMismatch, err)
		}
		if err != nil {
			return err
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: %q is no longer a regular file", ErrBlobMismatch, p)
		}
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
// Only scratch staging changes before all content has arrived and been
// checked. If installation fails, Root is empty and the next Sync recovers
// ownership from the journal.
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
	root, id, err := openWorkspaceDirectory(ws.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	records, parentID, err := openWorkspaceDirectory(filepath.Dir(ws.statePath))
	if err != nil {
		return nil, err
	}
	defer records.Close()
	if id != ws.state.DirID || parentID != ws.state.ParentID {
		return nil, fmt.Errorf("workspace or record directory was replaced")
	}
	if err := ws.checkRecord(records); err != nil {
		return nil, err
	}
	if err := checkAliases(root, want.Entries); err != nil {
		return nil, err
	}

	wanted := make(map[string]bool, len(want.Entries))
	names := slices.Clone(ws.state.Paths)
	for p := range ws.state.Pending {
		names = append(names, p)
	}
	for _, e := range want.Entries {
		wanted[e.Path] = true
		names = append(names, e.Path)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	view := &diskNames{root: root}
	have, err := ws.cache.readRoot(ctx, view, names)
	if err != nil {
		return nil, err
	}

	owned := make(map[string]bool, len(ws.state.Paths))
	for _, p := range ws.state.Paths {
		owned[p] = true
	}
	stage, err := openStage(root)
	if err != nil {
		return nil, err
	}
	if stage != nil {
		defer stage.Close()
		for p, marker := range ws.state.Pending {
			f := have[p]
			if f.info == nil {
				continue
			}
			expected, err := stage.Lstat(marker)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if err == nil && os.SameFile(f.info, expected) {
				owned[p] = true
			}
		}
	}
	remove, err := checkConflicts(view, want.Entries, owned, wanted)
	if err != nil {
		return nil, err
	}

	stats := &SyncStats{Files: len(want.Entries)}
	local := map[string]string{}
	for p, f := range have {
		if f.state == onDisk && f.entry.Type == EntryFile {
			local[f.entry.SHA256] = p
		}
	}
	var install []installation
	var writes []SnapshotEntry
	for _, e := range want.Entries {
		f := have[e.Path]
		if f.state == onDisk && f.entry == e && !remove[e.Path] {
			continue
		}
		if f.state == onDisk && f.entry.Type == EntryFile && f.entry.SHA256 == e.SHA256 && f.entry.Size != e.Size {
			return nil, fmt.Errorf("%q: %w", e.Path, ErrBlobMismatch)
		}
		put := installation{entry: e}
		f.entry.Exec = e.Exec
		if f.state == onDisk && f.entry == e && !remove[e.Path] {
			put.modeOnly = f.info
		} else {
			writes = append(writes, e)
		}
		install = append(install, put)
	}

	if len(install) == 0 && len(remove) == 0 && ws.state.Root == want.RootHash {
		return stats, nil
	}
	if len(install) > 0 {
		if err := ws.stage(ctx, root, args.Blobs, writes, local, stats); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, pinned := range []*os.Root{root, records} {
		info, err := os.Lstat(pinned.Name())
		if err != nil {
			return nil, err
		}
		bound, err := pinned.Stat(".")
		if err != nil {
			return nil, err
		}
		if !os.SameFile(info, bound) {
			return nil, fmt.Errorf("directory %s was replaced during staging", pinned.Name())
		}
	}
	if err := prepareInstall(root, install); err != nil {
		return nil, err
	}
	pending := make(map[string]string)
	for _, put := range install {
		if !owned[put.entry.Path] {
			marker := "owned-" + rand.Text()
			if err := root.Link(put.tmp, path.Join(syncDir, marker)); err != nil {
				return nil, err
			}
			pending[put.entry.Path] = marker
		}
	}
	previous := ws.state
	ws.state.Root, ws.state.Paths, ws.state.Pending = "", slices.Sorted(maps.Keys(owned)), pending
	ws.state.Files = ws.cache.files
	if err := ws.save(records); err != nil {
		ws.state = previous
		return nil, err
	}
	if err := ws.apply(ctx, root, install, remove, stats); err != nil {
		return nil, err
	}
	journal := ws.state
	ws.state.Pending = nil
	ws.state.Paths = make([]string, 0, len(want.Entries))
	for _, e := range want.Entries {
		ws.state.Paths = append(ws.state.Paths, e.Path)
	}
	if len(pending) > 0 {
		// Commit ownership before unlinking the witnesses. The unlink
		// changes ctime, so cache stats have to be taken after cleanup.
		if err := ws.save(records); err != nil {
			ws.state = journal
			return nil, err
		}
	}
	if stage != nil || len(install) != 0 {
		if err := root.RemoveAll(syncDir); err != nil {
			return nil, err
		}
	}
	if err := ws.verifyInstall(root, install); err != nil {
		return nil, err
	}
	ws.state.Root = want.RootHash
	if err := ws.save(records); err != nil {
		ws.state.Root = ""
		return nil, err
	}
	return stats, nil
}

// Recovery checks marker identities only through real directories. Keeping
// a link until the ownership record commits also precludes inode reuse.
func openStage(root *os.Root) (*os.Root, error) {
	for _, dir := range []string{stateDir, syncDir} {
		info, err := root.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) || (err == nil && !info.IsDir()) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	return root.OpenRoot(syncDir)
}

// checkAliases uses the destination filesystem to decide whether sibling
// names can coexist and whether it preserves their spelling. ASCII groups
// with distinct lowercase spellings need no probe.
func checkAliases(root *os.Root, entries []SnapshotEntry) error {
	groups := map[string]map[string]bool{}
	for _, e := range entries {
		for p := e.Path; p != "."; p = path.Dir(p) {
			dir, name := path.Dir(p), path.Base(p)
			if groups[dir] == nil {
				groups[dir] = map[string]bool{}
			}
			if groups[dir][name] {
				break
			}
			groups[dir][name] = true
		}
	}
	for dir, siblings := range groups {
		var probe []string
		folded := map[string]string{}
		unicode := false
		collide := false
		for name := range siblings {
			lower := strings.ToLower(name)
			collide = collide || folded[lower] != ""
			folded[lower] = name
			unicode = unicode || !isASCII(name)
		}
		if unicode {
			probe = slices.Collect(maps.Keys(siblings))
			probe = append(probe, ".cv", ".git")
		} else if collide {
			probe = slices.Collect(maps.Keys(siblings))
		}
		if len(probe) == 0 {
			continue
		}
		scratch := ".cv-name-check-" + rand.Text()
		if err := root.Mkdir(scratch, 0o700); err != nil {
			return err
		}
		probeErr := func() error {
			for _, name := range slices.Compact(slices.Sorted(slices.Values(probe))) {
				if err := root.Mkdir(path.Join(scratch, name), 0o700); err != nil {
					return fmt.Errorf("destination cannot represent %q in %q: %w", name, dir, err)
				}
			}
			names, err := fs.ReadDir(root.FS(), scratch)
			if err != nil {
				return err
			}
			for _, name := range names {
				if !slices.Contains(probe, name.Name()) {
					return fmt.Errorf("destination changes a filename spelling in %q to %q", dir, name.Name())
				}
			}
			return nil
		}()
		if removeErr := root.RemoveAll(scratch); probeErr != nil || removeErr != nil {
			return errors.Join(probeErr, removeErr)
		}
	}
	return nil
}

func isASCII(name string) bool {
	for i := range len(name) {
		if name[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// checkConflicts accounts for what is on disk before any blobs are fetched.
// Directory-to-file and spelling changes can remove a directory only if
// every file below it is owned and due to be replaced or removed.
func checkConflicts(view *diskNames, entries []SnapshotEntry, owned, wanted map[string]bool) (map[string]bool, error) {
	ownedDirs := map[string]bool{}
	remove := map[string]bool{}
	for p := range owned {
		for d := path.Dir(p); d != "." && !ownedDirs[d]; d = path.Dir(d) {
			ownedDirs[d] = true
		}
		actual, d, err := view.lookup(p)
		if err != nil {
			return nil, err
		}
		if actual == p && !d.IsDir() && !wanted[p] {
			remove[p] = true
		}
	}
	checked := map[string]bool{}
	for _, e := range entries {
		for p := e.Path; p != "." && !checked[p]; p = path.Dir(p) {
			checked[p] = true
			actual, d, err := view.lookup(p)
			if err != nil {
				return nil, err
			}
			if d == nil || (p != e.Path && actual == p && d.IsDir()) {
				continue
			}
			if !d.IsDir() {
				if !owned[actual] && !ownedDirs[actual] {
					return nil, workspaceConflict(e.Path, actual)
				}
				if !owned[actual] || actual != p || p != e.Path {
					remove[actual] = true
				}
				continue
			}
			err = fs.WalkDir(view.root.FS(), actual, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if d.IsDir() {
					if p != actual && !ownedDirs[p] && !owned[p] {
						return workspaceConflict(e.Path, p)
					}
					return nil
				}
				if !owned[p] || wanted[p] {
					return workspaceConflict(e.Path, p)
				}
				remove[p] = true
				return nil
			})
			if err != nil {
				return nil, err
			}
			if !owned[actual] && !ownedDirs[actual] {
				return nil, workspaceConflict(e.Path, actual)
			}
			// A spelling change can leave an empty directory even when
			// no owned files are left under it.
			if actual != p {
				remove[actual] = true
			}
		}
	}
	return remove, nil
}

func workspaceConflict(wanted, existing string) error {
	return fmt.Errorf("the snapshot needs %q, and unowned workspace entry %q is in the way; use a new workspace", wanted, existing)
}

// stage brings each content that write needs into syncDir, checked, from
// the workspace itself where it can (a file renamed or copied) and from
// blobs otherwise. Content left by a sync that stopped is used.
func (ws *Workspace) stage(ctx context.Context, root *os.Root, blobs Blobs, write []SnapshotEntry, local map[string]string, stats *SyncStats) error {
	// Refuse collisions with recipe outputs at the staging boundary.
	for _, d := range []string{stateDir, syncDir} {
		info, err := root.Lstat(d)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			if err := root.Mkdir(d, 0o700); err != nil {
				return err
			}
		case err != nil:
			return err
		case !info.IsDir():
			return workspaceConflict(syncDir, d)
		}
	}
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
		// Resume by validating into a fresh private file. The old stage
		// may have the wrong mode, a stale mtime or a hard-linked inode.
		staged := stagedName(h)
		info, err := root.Lstat(staged)
		switch {
		case err == nil && info.Mode().IsRegular():
			tmp := syncDir + "/resume-" + rand.Text()
			err := copyInside(root, staged, tmp, e)
			if err == nil {
				if err := root.Rename(tmp, staged); err != nil {
					return err
				}
				delete(missing, h)
				continue
			}
			if !errors.Is(err, ErrBlobMismatch) {
				return err
			}
		case err != nil && !errors.Is(err, fs.ErrNotExist):
			return err
		case err == nil && info.IsDir():
			return workspaceConflict(staged, staged)
		}
		if p, ok := local[h]; ok {
			err := copyInside(root, p, staged, e)
			if err == nil {
				delete(missing, h)
			} else if !errors.Is(err, ErrBlobMismatch) {
				return err
			}
		}
	}
	if len(missing) == 0 {
		return nil
	}
	if blobs == nil {
		return fmt.Errorf("no blob source for %d missing contents", len(missing))
	}

	var mu sync.Mutex
	got := map[string]bool{}
	err := blobs.Fetch(ctx, slices.Sorted(maps.Keys(missing)), func(h string, r io.Reader) error {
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

func copyInside(root *os.Root, from, to string, e SnapshotEntry) error {
	f, err := root.OpenFile(from, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return ErrBlobMismatch
	}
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
	extra, err := io.CopyN(io.Discard, r, 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if extra > 0 || n != e.Size || hex.EncodeToString(h.Sum(nil)) != e.SHA256 {
		return ErrBlobMismatch
	}
	return nil
}

type installation struct {
	entry    SnapshotEntry
	modeOnly fs.FileInfo
	tmp      string
	info     fs.FileInfo
}

func prepareInstall(root *os.Root, installs []installation) error {
	uses := map[string]int{}
	for _, put := range installs {
		if put.entry.Type == EntryFile && put.modeOnly == nil {
			uses[put.entry.SHA256]++
		}
	}
	for i := range installs {
		put := &installs[i]
		e := put.entry
		tmp := syncDir + "/place-" + rand.Text()
		switch {
		case e.Type == EntrySymlink:
			if err := root.Symlink(e.Target, tmp); err != nil {
				return err
			}
		case put.modeOnly != nil:
			if err := copyInside(root, e.Path, tmp, e); err != nil {
				return err
			}
			modTime := put.modeOnly.ModTime()
			if err := root.Chtimes(tmp, modTime, modTime); err != nil {
				return err
			}
		default:
			uses[e.SHA256]--
			if uses[e.SHA256] == 0 {
				tmp = stagedName(e.SHA256)
			} else if err := copyInside(root, stagedName(e.SHA256), tmp, e); err != nil {
				return err
			}
		}
		if e.Type == EntryFile && e.Exec {
			if err := root.Chmod(tmp, 0o755); err != nil {
				return err
			}
		}
		var err error
		put.tmp = tmp
		put.info, err = root.Lstat(tmp)
		if err != nil {
			return err
		}
	}
	return nil
}

func (ws *Workspace) apply(ctx context.Context, root *os.Root, installs []installation, remove map[string]bool, stats *SyncStats) error {
	// A directory whose spelling changes follows its contents.
	removals := slices.Sorted(maps.Keys(remove))
	slices.Reverse(removals)
	for _, p := range removals {
		info, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if info.IsDir() {
			if err := removeEmptyDirs(root, p); err != nil {
				return err
			}
		} else {
			if err := root.Remove(p); err != nil {
				return err
			}
			stats.Removed++
		}
		delete(ws.cache.files, p)
	}
	for _, p := range removals {
		for d := path.Dir(p); d != "."; d = path.Dir(d) {
			err := root.Remove(d)
			if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
				break
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	ready := map[string]bool{}
	for _, put := range installs {
		if err := ctx.Err(); err != nil {
			return err
		}
		e := put.entry
		dir := path.Dir(e.Path)
		if !ready[dir] {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			ready[dir] = true
		}
		info, err := root.Lstat(e.Path)
		if err == nil && info.IsDir() {
			if err := removeEmptyDirs(root, e.Path); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := root.Rename(put.tmp, e.Path); err != nil {
			return err
		}
		if put.modeOnly == nil {
			stats.Written++
		} else {
			stats.ModeChanged++
		}
	}

	return nil
}

// removeEmptyDirs removes a directory that holds only directories. Any
// files that were there had to be in the checked removal set.
func removeEmptyDirs(root *os.Root, dir string) error {
	entries, err := fs.ReadDir(root.FS(), dir)
	if err != nil {
		return err
	}
	for _, d := range entries {
		if d.IsDir() {
			if err := removeEmptyDirs(root, path.Join(dir, d.Name())); err != nil {
				return err
			}
		}
	}
	return root.Remove(dir)
}

// verifyInstall ties the checked bytes to the final directory entry and
// checks its spelling and metadata. Unchanged entries were verified before
// installation and no write or metadata update touches their inodes.
func (ws *Workspace) verifyInstall(root *os.Root, installs []installation) error {
	if len(installs) == 0 {
		return nil
	}
	time.Sleep(fineTick)
	view := diskNames{root: root}
	for _, put := range installs {
		e := put.entry
		actual, _, err := view.lookup(e.Path)
		if err != nil {
			return err
		}
		info, err := root.Lstat(e.Path)
		if err != nil {
			return err
		}
		if actual != e.Path || !os.SameFile(put.info, info) || !put.info.ModTime().Equal(info.ModTime()) {
			return fmt.Errorf("%q changed while it was being installed", e.Path)
		}
		delete(ws.cache.files, e.Path)
		if e.Type == EntrySymlink {
			target, err := root.Readlink(e.Path)
			if err != nil {
				return err
			}
			if linkEntry(e.Path, target) != e {
				return fmt.Errorf("installed link %q does not match the snapshot", e.Path)
			}
			continue
		}
		if !info.Mode().IsRegular() || fileEntry(e.Path, info, e.SHA256) != e {
			return fmt.Errorf("installed file %q does not match the snapshot", e.Path)
		}
		stat, ok := statOf(info)
		if wait, still := settled(stat.Changed); ok && still && wait == 0 {
			stat.SHA256 = e.SHA256
			ws.cache.files[e.Path] = stat
		}
	}
	return nil
}
