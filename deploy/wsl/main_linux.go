// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// The WSL boot hook runs before the first runner connection. Only the
// device setup needs privilege. Never follow workspace paths as root.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	slots  = "/home/cv/workspace/workspaces"
	status = "/run/cv-boot"
	helper = "/usr/local/sbin/cv-wsl"
	binary = "/usr/local/bin/cv"
)

func main() {
	if len(os.Args) != 2 {
		fail(errors.New("expected boot, anchor, restore, check or serve"))
	}
	switch os.Args[1] {
	case "boot":
		if os.Geteuid() != 0 {
			fail(errors.New("boot requires root"))
		}
		msg, err := boot()
		if err != nil {
			msg = "failed: " + err.Error()
		}
		if e := os.WriteFile(status, []byte(msg+"\n"), 0644); e != nil {
			fail(errors.Join(err, e))
		}
		if err != nil {
			fail(err)
		}
	case "anchor", "restore", "check", "serve":
		if os.Geteuid() == 0 {
			fail(errors.New("run as cv"))
		}
		if os.Args[1] == "restore" || os.Args[1] == "anchor" {
			if err := requiredSlots(); err != nil {
				fail(err)
			}
			n, err := updateSlots(slots, os.Args[1] == "anchor")
			if err != nil {
				fail(err)
			}
			fmt.Printf("%d workspaces", n)
			return
		}
		msg, err := health()
		if err != nil {
			fail(err)
		}
		if os.Args[1] == "check" {
			fmt.Println(msg)
			return
		}
		fail(syscall.Exec(binary, []string{binary, "-runner-stdio", "/home/cv/workspace"}, os.Environ()))
	default:
		fail(errors.New("unknown operation"))
	}
}

func fail(err error) { fmt.Fprintln(os.Stderr, "cv-runner unhealthy:", err); os.Exit(1) }

func boot() (string, error) {
	expected, err := os.ReadFile("/etc/cv-root-uuid")
	if err != nil {
		return "", err
	}
	source, err := exec.Command("/usr/bin/findmnt", "-nro", "SOURCE", "-t", "ext4", "-M", "/").Output()
	if err != nil {
		return "", fmt.Errorf("finding ext4 root: %w", err)
	}
	uuid, err := exec.Command("/usr/sbin/blkid", "-p", "-s", "UUID", "-o", "value", "--", strings.TrimSpace(string(source))).Output()
	if err != nil {
		return "", fmt.Errorf("reading root UUID: %w", err)
	}
	if len(strings.TrimSpace(string(uuid))) != 36 || !bytes.Equal(bytes.TrimSpace(uuid), bytes.TrimSpace(expected)) {
		return "", fmt.Errorf("root UUID %q, expected %q", uuid, expected)
	}
	// WSL ships the host modules but does not load the CPU backend.
	if _, err := os.Stat("/dev/kvm"); errors.Is(err, os.ErrNotExist) {
		cpu, err := os.ReadFile("/proc/cpuinfo")
		if err != nil {
			return "", err
		}
		var module string
		switch {
		case bytes.Contains(cpu, []byte("AuthenticAMD")):
			module = "kvm_amd"
		case bytes.Contains(cpu, []byte("GenuineIntel")):
			module = "kvm_intel"
		default:
			return "", errors.New("unknown CPU vendor for KVM")
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			out, loadErr := exec.Command("/usr/sbin/modprobe", module).CombinedOutput()
			_, statErr := os.Stat("/dev/kvm")
			if statErr == nil {
				break
			}
			if !errors.Is(statErr, os.ErrNotExist) || time.Now().After(deadline) {
				return "", fmt.Errorf("loading %s: %w %s", module, errors.Join(statErr, loadErr), out)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	if out, err := exec.Command("/usr/bin/chgrp", "kvm", "/dev/kvm").CombinedOutput(); err != nil {
		return "", fmt.Errorf("KVM group: %w %s", err, out)
	}
	if err := os.Chmod("/dev/kvm", 0660); err != nil {
		return "", err
	}
	out, err := exec.Command("/usr/sbin/runuser", "-u", "cv", "--", helper, "restore").CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("restoring identities: %w %s", err, out)
	}
	return fmt.Sprintf("ready %s %s", bytes.TrimSpace(uuid), out), nil
}

func health() (string, error) {
	// WSL can deliver the first command while the boot hook is running.
	deadline := time.Now().Add(30 * time.Second)
	for {
		b, err := os.ReadFile(status)
		if errors.Is(err, os.ErrNotExist) && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if err != nil {
			return "", fmt.Errorf("no WSL boot result (check /etc/wsl.conf and hook stderr): %w", err)
		}
		msg := strings.TrimSpace(string(b))
		if !strings.HasPrefix(msg, "ready ") {
			return "", fmt.Errorf("boot: %s", msg)
		}
		k, err := os.OpenFile("/dev/kvm", os.O_RDWR, 0)
		if err != nil {
			return "", err
		}
		if err = k.Close(); err != nil {
			return "", err
		}
		if err = requiredSlots(); err != nil {
			return "", err
		}
		return msg, nil
	}
}

type directory struct {
	Dev, Ino uint64
	Birth    int64
}

func localDir(path string) (directory, error) {
	var root syscall.Stat_t
	if err := syscall.Stat("/", &root); err != nil {
		return directory{}, err
	}
	var st unix.Statx_t
	const need = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_BTIME
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, need, &st); err != nil {
		return directory{}, fmt.Errorf("%s: %w", path, err)
	}
	dev := unix.Mkdev(st.Dev_major, st.Dev_minor)
	if st.Mode&unix.S_IFMT != unix.S_IFDIR || dev != root.Dev {
		return directory{}, fmt.Errorf("%s is not a directory on the verified root", path)
	}
	birth := time.Unix(st.Btime.Sec, int64(st.Btime.Nsec)).UnixNano()
	if st.Mask&need != need || birth == 0 {
		return directory{}, fmt.Errorf("%s lacks a stable directory identity; use a fresh workspace", path)
	}
	return directory{Dev: dev, Ino: st.Ino, Birth: birth}, nil
}

var slotName = regexp.MustCompile("^[0-9a-f]{64}$")

// Freeze the original grants at enrolment. A missing slot cannot be
// distinguished from an unintended empty replacement by counting slots.
func requiredSlots() error {
	if _, err := localDir(slots); err != nil {
		return err
	}
	b, err := os.ReadFile("/etc/cv-workspaces")
	if err != nil {
		return err
	}
	names := strings.Fields(string(b))
	if len(names) == 0 {
		return errors.New("empty /etc/cv-workspaces")
	}
	for _, name := range names {
		if !slotName.MatchString(name) {
			return fmt.Errorf("invalid workspace name %q", name)
		}
		slot := filepath.Join(slots, name)
		if _, err := localDir(slot); err != nil {
			return err
		}
		if _, err := localDir(filepath.Join(slot, "tree")); err != nil {
			return err
		}
		if _, err := os.Lstat(filepath.Join(slot, "tree.json")); err != nil {
			return err
		}
	}
	return nil
}

func updateSlots(base string, anchor bool) (int, error) {
	if _, err := localDir(base); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(base)
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 {
		return 0, errors.New("no runner workspaces")
	}
	for _, e := range entries {
		if !slotName.MatchString(e.Name()) {
			return 0, fmt.Errorf("unexpected workspace %q", e.Name())
		}
		if err := refresh(filepath.Join(base, e.Name()), anchor); err != nil {
			return 0, fmt.Errorf("%s: %w", e.Name(), err)
		}
	}
	return len(entries), nil
}

type identity struct {
	Dev uint64
	Ino uint64
}

func refresh(slot string, anchor bool) error {
	parent, err := localDir(slot)
	if err != nil {
		return err
	}
	tree := filepath.Join(slot, "tree")
	dir, err := localDir(tree)
	if err != nil {
		return err
	}
	path := filepath.Join(slot, "tree.json")
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("tree.json is not a regular file")
	}
	// cv creates both directories before writing the record. Even a
	// recycled inode cannot explain a later birth. Equal times are
	// possible when creation and the write share a filesystem tick.
	if anchor && max(dir.Birth, parent.Birth) > info.ModTime().UnixNano() {
		return errors.New("workspace or record directory is newer than tree.json; inspect workspace before reuse")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	next, err := rebind(b, tree, dir, parent, anchor)
	if err != nil || next == nil {
		return err
	}
	// Commit one record atomically. A power loss between slots is safe:
	// the next boot also accepts records already on the current device.
	f, err := os.CreateTemp(slot, ".identity-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // best effort after a failed write or rename
	if _, err = f.Write(next); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(slot)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func rebind(b []byte, tree string, dir, parent directory, anchor bool) ([]byte, error) {
	var rec struct {
		Dir         string
		Directory   identity
		Parent      identity `json:"record_parent"`
		DirBirth    int64    `json:"directory_birth_ns"`
		ParentBirth int64    `json:"record_parent_birth_ns"`
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, err
	}
	if rec.Dir != tree || rec.Directory.Ino != dir.Ino || rec.Parent.Ino != parent.Ino || rec.Directory.Dev == 0 || rec.Directory.Dev != rec.Parent.Dev {
		return nil, errors.New("tree.json path, inode or device pair mismatch; inspect workspace before reuse")
	}
	// Only explicit enrolment on a verified, idle installation may
	// introduce both anchors. Boot never learns them, even on the same
	// device: ext4 can recycle every inode in the manifest.
	if dir.Birth == 0 || parent.Birth == 0 || dir.Dev != parent.Dev {
		return nil, errors.New("cannot verify live workspace identities")
	}
	if anchor && rec.Directory.Dev != dir.Dev {
		return nil, errors.New("cannot anchor after a device change; use a fresh workspace")
	}
	if rec.DirBirth == 0 && rec.ParentBirth == 0 && anchor {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(b, &fields); err != nil {
			return nil, err
		}
		fields["directory_birth_ns"] = json.RawMessage(fmt.Sprint(dir.Birth))
		fields["record_parent_birth_ns"] = json.RawMessage(fmt.Sprint(parent.Birth))
		return json.Marshal(fields)
	}
	if rec.DirBirth != dir.Birth || rec.ParentBirth != parent.Birth {
		return nil, errors.New("missing or mismatched directory creation times; inspect workspace before reuse")
	}
	if rec.Directory.Dev == dir.Dev {
		return nil, nil
	}
	// Preserve unknown fields and all file cache entries. Old file device
	// numbers naturally miss the cache on the first sync.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return nil, err
	}
	for _, key := range []string{"directory", "record_parent"} {
		var id map[string]json.RawMessage
		if err := json.Unmarshal(fields[key], &id); err != nil {
			return nil, err
		}
		id["dev"] = json.RawMessage(fmt.Sprint(dir.Dev))
		raw, err := json.Marshal(id)
		if err != nil {
			return nil, err
		}
		fields[key] = raw
	}
	return json.Marshal(fields)
}
