// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// 🎯T72.1: what a snapshot reads and a sync changes is reached by handle,
// never by a path that something else can redirect meanwhile. A path inside
// an os.Root is not that: the Root follows any symlink that stays inside it,
// the last component's too, whatever O_NOFOLLOW says. So each directory is
// opened from its parent's handle one name at a time, and the name must
// still be that very directory.

var (
	errNotPinned  = errors.New("is not a directory, or changed while it was opened")
	errNotRegular = errors.New("is not a regular file, or changed while it was opened")
)

// openSubdir pins the directory called name in dir.
func openSubdir(dir *os.Root, name string) (*os.Root, error) {
	before, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !before.IsDir() {
		return nil, fmt.Errorf("%q %w", name, errNotPinned)
	}
	sub, err := dir.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	// The stat after the open decides: it must name what was opened.
	after, err := dir.Lstat(name)
	if err == nil {
		var held fs.FileInfo
		if held, err = sub.Stat("."); err == nil && (!after.IsDir() || !os.SameFile(after, held)) {
			err = fmt.Errorf("%q %w", name, errNotPinned)
		}
	}
	if err != nil {
		sub.Close()
		return nil, err
	}
	return sub, nil
}

// openDirPath pins the directory p below root. The caller closes it.
func openDirPath(root *os.Root, p string) (*os.Root, error) {
	if p == "." {
		return root.OpenRoot(".")
	}
	dir := root
	for name := range strings.SplitSeq(p, "/") {
		sub, err := openSubdir(dir, name)
		if dir != root {
			dir.Close()
		}
		if err != nil {
			return nil, err
		}
		dir = sub
	}
	return dir, nil
}

// makeDirPath is openDirPath that creates what is missing.
func makeDirPath(root *os.Root, p string, mode fs.FileMode) (*os.Root, error) {
	dir, err := root.OpenRoot(".")
	if err != nil || p == "." {
		return dir, err
	}
	for name := range strings.SplitSeq(p, "/") {
		if err := dir.Mkdir(name, mode); err != nil && !errors.Is(err, fs.ErrExist) {
			dir.Close()
			return nil, err
		}
		sub, err := openSubdir(dir, name)
		dir.Close()
		if err != nil {
			return nil, err
		}
		dir = sub
	}
	return dir, nil
}

// openRegular opens the regular file called name in dir, and nothing that
// the name links to.
func openRegular(dir *os.Root, name string) (*os.File, fs.FileInfo, error) {
	before, err := dir.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !before.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%q %w", name, errNotRegular)
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || !os.SameFile(before, info)) {
		err = fmt.Errorf("%q %w", name, errNotRegular)
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// walkPinned visits what is below dir, which its tree calls prefix, going
// into each directory that enter accepts. visit is given a directory's
// pinned handle, and says whether to go on into it.
func walkPinned(dir *os.Root, prefix string, enter func(rel string) bool, visit func(rel string, sub *os.Root) (bool, error)) error {
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, d := range entries {
		rel := path.Join(prefix, d.Name())
		if !d.IsDir() {
			if _, err := visit(rel, nil); err != nil {
				return err
			}
			continue
		}
		if !enter(rel) {
			continue
		}
		if snapshotHooks.dir != nil {
			snapshotHooks.dir(rel)
		}
		sub, err := openSubdir(dir, d.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading %q: %w", rel, err)
		}
		into, err := visit(rel, sub)
		if err == nil && into {
			err = walkPinned(sub, rel, enter, visit)
		}
		sub.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// renameBetween renames a name in one pinned directory to a name in
// another, which os.Root cannot say.
func renameBetween(from *os.Root, fromName string, to *os.Root, toName string) error {
	f, err := from.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	t, err := to.Open(".")
	if err != nil {
		return err
	}
	defer t.Close()
	if err := unix.Renameat(int(f.Fd()), fromName, int(t.Fd()), toName); err != nil {
		return &os.LinkError{Op: "renameat", Old: fromName, New: toName, Err: err}
	}
	return nil
}
