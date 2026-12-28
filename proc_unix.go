// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"syscall"
	"time"
)

func lockExclusive(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

// Waiters share the lock on the job directory. Upgrade without blocking
// to find out whether this is the last waiter. Both operations run inside
// a ledger write transaction, so concurrent departures are serialized.
func joinNoticeWaiters(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
}

func lastNoticeWaiter(dir *os.File) (bool, error) {
	fd := int(dir.Fd())
	err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	// Drop either lock before the transaction lets the next waiter in.
	if unlockErr := syscall.Flock(fd, syscall.LOCK_UN); unlockErr != nil {
		return false, unlockErr
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// detachedProcAttr puts a detached job in a new session: no controlling
// terminal, and a process group of its own that the caller's signals do
// not reach.
func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

// recipeProcAttr puts a pool recipe in its own process group so losing
// its lease (or a later holder taking over a lapsed exclusive slot) can
// stop that recipe without touching unrelated recipes or cv itself.
func recipeProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// A verifiedGroup is a process group in which a process carrying token was
// found. A group id is free for another process to take as soon as the
// group empties, so having been verified once proves nothing later: look
// checks each time that it is still the same group, and signal, the one
// place that signals a recorded group, always looks first.
type verifiedGroup struct {
	pgid    int
	token   string
	members map[int]uint64 // the start time of each pid at the last look
	seen    uint64         // when the group last existed for certain, on startClock
}

// A groupMember is a process in a process group. A dead one has exited but
// not been reaped: it cannot be signalled, yet still holds its pid and its
// group's id.
type groupMember struct {
	pid     int
	started uint64 // on startClock; tells apart two processes that had the same pid
	dead    bool
}

// groupForkGap is how long after the group was last seen an unknown process
// in it can have started and still be taken for a child of the members seen
// then. For another group to have the id, the system must first hand out all
// its other pids, which takes longer. Both times are the kernel's: how late
// cv looks, on a loaded machine, says nothing about whose child it finds.
const groupForkGap = 3 * time.Second

// verifyGroup returns process group pgid if a live process in it carries
// token in its command line or environment, or nil if none does. It
// refuses PID <= 1 and this process's own group.
func verifyGroup(pgid int, token string) (*verifiedGroup, error) {
	if pgid <= 1 || token == "" || pgid == syscall.Getpgrp() {
		return nil, nil
	}
	g := &verifiedGroup{pgid: pgid, token: token}
	members, err := groupMembers(pgid)
	at := startClock()
	if err != nil {
		return nil, fmt.Errorf("listing process group %d: %w", pgid, err)
	}
	if !g.tokenIn(members) {
		return nil, nil
	}
	g.remember(members, at)
	return g, nil
}

// pgidHasToken reports whether any live process in process group pgid
// carries token.
func pgidHasToken(pgid int, token string) bool {
	g, err := verifyGroup(pgid, token)
	return err == nil && g != nil
}

func (g *verifiedGroup) tokenIn(members []groupMember) bool {
	return slices.ContainsFunc(members, func(m groupMember) bool {
		return !m.dead && processHasToken(m.pid, g.token)
	})
}

func (g *verifiedGroup) remember(members []groupMember, at uint64) {
	g.members = make(map[int]uint64, len(members))
	for _, m := range members {
		g.members[m.pid] = m.started
	}
	g.seen = at
}

// look reports whether the group still has a live member and is still the
// one that was verified.
func (g *verifiedGroup) look() (bool, error) {
	members, err := groupMembers(g.pgid)
	if err == nil && !anyLive(members) && syscall.Kill(-g.pgid, 0) == nil {
		// The listing is not a snapshot: it can miss a child whose parent
		// exited meanwhile.
		members, err = groupMembers(g.pgid)
	}
	at := startClock()
	if err != nil {
		return false, fmt.Errorf("listing process group %d: %w", g.pgid, err)
	}
	if !anyLive(members) || !g.sameAs(members) {
		return false, nil
	}
	g.remember(members, at)
	return true, nil
}

func anyLive(members []groupMember) bool {
	return slices.ContainsFunc(members, func(m groupMember) bool { return !m.dead })
}

// sameAs reports whether members, just listed under the group's id, are
// the group last seen and not another that took the id since.
//
// The token alone cannot tell: macOS hides the environment of platform
// binaries such as sleep, so what outlives a recipe's shell shows none.
func (g *verifiedGroup) sameAs(members []groupMember) bool {
	known := false
	for _, m := range members {
		started, ok := g.members[m.pid]
		ok = ok && started == m.started
		if m.pid == g.pgid && !ok {
			return false // a pid is not reused while its group exists
		}
		known = known || ok
	}
	// The group has not emptied while someone seen in it is still there.
	if known || g.tokenIn(members) {
		return true
	}
	// Everyone seen last time has gone. A child forked as they went is
	// still the group's; another recipe's process is not.
	return slices.ContainsFunc(members, func(m groupMember) bool {
		return m.started <= g.seen+uint64(groupForkGap.Microseconds())
	}) && !slices.ContainsFunc(members, func(m groupMember) bool {
		return processHasToken(m.pid, "CV_LEASE_TOKEN=") || processHasToken(m.pid, "# cv-lease=")
	})
}

// signal sends sig to the group if it is still the one that was verified.
// A group that has gone, or has only unreaped members left, is not an
// error.
func (g *verifiedGroup) signal(sig syscall.Signal) error {
	if live, err := g.look(); err != nil || !live {
		return err
	}
	return g.send(sig)
}

// send sends sig to the group. The caller has just looked at it, or
// verified it.
func (g *verifiedGroup) send(sig syscall.Signal) error {
	err := syscall.Kill(-g.pgid, sig)
	if err == nil {
		// Its members may fork until the signal lands, however long after
		// the look that is.
		g.seen = startClock()
		return nil
	}
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	if errors.Is(err, syscall.EPERM) {
		// macOS also says this when the last live member has just exited.
		if live, lookErr := g.look(); lookErr == nil && !live {
			return nil
		}
	}
	return err
}

// waitGone looks at the group every interval until it has gone, and
// reports whether it went within limit.
func (g *verifiedGroup) waitGone(limit, interval time.Duration) (bool, error) {
	for deadline := time.Now().Add(limit); ; time.Sleep(interval) {
		if live, err := g.look(); err != nil || !live {
			return err == nil, err
		}
		if !time.Now().Before(deadline) {
			return false, nil
		}
	}
}

// kill sends SIGTERM to the group, and SIGKILL to what is left of it after
// grace. Like send, it is for a group just looked at or verified.
func (g *verifiedGroup) kill(grace time.Duration) error {
	if err := g.send(syscall.SIGTERM); err != nil {
		return err
	}
	if gone, err := g.waitGone(grace, 50*time.Millisecond); err != nil || gone {
		return err
	}
	if err := g.signal(syscall.SIGKILL); err != nil {
		return err
	}
	_, err := g.waitGone(2*time.Second, 20*time.Millisecond)
	return err
}

// killVerifiedProcessGroup terminates process group pgid only if a live
// process in that group still carries token in its command line or
// environment. If the group has already exited or its PID/PGID was
// reused by an unrelated process, now or while this waits, that process
// is not signalled.
func killVerifiedProcessGroup(pgid int, token string, grace time.Duration) error {
	g, err := verifyGroup(pgid, token)
	if g == nil {
		return err
	}
	return g.kill(grace)
}

// pauseVerifiedProcessGroup sends SIGSTOP to process group pgid only if a
// live process in that group still carries token.
func pauseVerifiedProcessGroup(pgid int, token string) error {
	return signalVerifiedProcessGroup(pgid, token, syscall.SIGSTOP)
}

// resumeVerifiedProcessGroup sends SIGCONT to process group pgid only if a
// live process in that group still carries token.
func resumeVerifiedProcessGroup(pgid int, token string) error {
	return signalVerifiedProcessGroup(pgid, token, syscall.SIGCONT)
}

func signalVerifiedProcessGroup(pgid int, token string, sig syscall.Signal) error {
	g, err := verifyGroup(pgid, token)
	if g == nil {
		return err
	}
	return g.send(sig)
}

// processGroupOf returns pid's process group, or 0 when it cannot be read.
func processGroupOf(pid int) int {
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return 0
	}
	return pgid
}
