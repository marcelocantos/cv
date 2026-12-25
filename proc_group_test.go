// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// startGroup starts script in a process group of its own and returns the
// group's id. Unless leaderExits, the shell stays as its leader until the
// test ends.
func startGroup(t *testing.T, script string, leaderExits bool) int {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = recipeProcAttr()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	if leaderExits {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if len(liveMembers(t, pgid)) > 0 {
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
			}
		})
		return pgid
	}
	// The leader stays unreaped, so its id is this group's until then.
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_ = cmd.Wait()
	})
	return pgid
}

func liveMembers(t *testing.T, pgid int) []groupMember {
	t.Helper()
	members, err := groupMembers(pgid)
	if err != nil {
		t.Fatal(err)
	}
	var live []groupMember
	for _, m := range members {
		if !m.dead {
			live = append(live, m)
		}
	}
	return live
}

// Each case is a real process group and what a verified group remembers of
// its last look at that id. kill must stop the group that was verified, and
// must not touch another that has taken the id since.
func TestAVerifiedGroupIsCheckedAgainBeforeEverySignal(t *testing.T) {
	const (
		stays   = "sleep 600\nexit $?"
		orphans = "sleep 600 </dev/null >/dev/null 2>&1 &"
	)
	nobody := func(int) map[int]uint64 { return map[int]uint64{} }
	// How long after the last look the process now in the group started. Not
	// by hours: the machine may have booted only minutes ago, and Linux
	// counts from then.
	const soon, tooLate = groupForkGap - time.Second, groupForkGap + time.Second
	for _, tc := range []struct {
		name        string
		script      string
		leaderExits bool
		remembered  func(pgid int) map[int]uint64
		startedPast time.Duration
		wantKilled  bool
	}{
		{"another process has the leader's pid", stays, false,
			func(pgid int) map[int]uint64 { return map[int]uint64{pgid: 1} }, soon, false},
		{"a leader appears after the group's own had gone", stays, false, nobody, soon, false},
		{"another group's leader has come and gone", orphans, true, nobody, tooLate, false},
		{"another recipe's process is in it", "sh -c '# cv-lease=another\nsleep 600\nexit' </dev/null >/dev/null 2>&1 &", true, nobody, soon, false},
		// macOS hides the token of these: they are known by continuity.
		{"a child was forked as the shell died", orphans, true, nobody, soon, true},
		{"a member seen before is still there", orphans, true, func(pgid int) map[int]uint64 {
			seen := map[int]uint64{}
			for _, m := range liveMembers(t, pgid) {
				seen[m.pid] = m.started
			}
			return seen
		}, tooLate, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pgid := startGroup(t, tc.script, tc.leaderExits)
			live := liveMembers(t, pgid)
			if len(live) == 0 {
				t.Fatal("the group has no live member to test with")
			}
			g := &verifiedGroup{pgid: pgid, token: newToken(), members: tc.remembered(pgid),
				seen: live[0].started - uint64(tc.startedPast.Microseconds())}
			if found, err := g.look(); err != nil {
				t.Fatal(err)
			} else if found {
				if err := g.kill(testWaitLimit); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.wantKilled {
				// SIGTERM would end it at once; give a stray one time to.
				time.Sleep(100 * time.Millisecond)
			}
			if killed := len(liveMembers(t, pgid)) == 0; killed != tc.wantKilled {
				t.Fatalf("killed = %v, want %v", killed, tc.wantKilled)
			}
		})
	}
}

// A process that has exited but not been reaped keeps its group's id. That
// group is gone: waiting for it wastes the whole grace time (Linux), and
// macOS refuses to signal it, which must not stop CancelJob from freeing
// the job's slot.
func TestAGroupWithOnlyUnreapedMembersIsGone(t *testing.T) {
	token := newToken()
	pgid := startGroup(t, "# cv-lease="+token+"\nsleep 600\nexit $?", false)
	g, err := verifyGroup(pgid, token)
	if err != nil || g == nil {
		t.Fatalf("verifyGroup = %v, %v; want the group", g, err)
	}
	start := time.Now()
	if err := killVerifiedProcessGroup(pgid, token, testWaitLimit); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > testWaitLimit/2 {
		t.Fatalf("killing a group whose leader is not reaped took %v", took)
	}
	if members, err := groupMembers(pgid); err != nil || len(members) == 0 || !members[0].dead {
		t.Fatalf("members = %+v, %v; want the unreaped leader", members, err)
	}
	if err := g.signal(syscall.SIGKILL); err != nil {
		t.Fatalf("signalling a group with only a zombie left: %v", err)
	}
}

// On a loaded machine cv's own next look can come late. How late says
// nothing about whose child it finds there, so what a recipe's shell forked
// as the SIGTERM landed is still the recipe's, though it shows no token.
func TestAChildForkedAsTheShellDiedIsKnownAtALateLook(t *testing.T) {
	token := newToken()
	ready := filepath.Join(t.TempDir(), "ready")
	recipe := exec.Command("sh", "-c", "# cv-lease="+token+`
trap 'sleep 600 </dev/null >/dev/null 2>&1 & exit' TERM
touch "$0"
while :; do sleep 0.05; done`, ready)
	recipe.SysProcAttr = recipeProcAttr()
	if err := recipe.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := recipe.Process.Pid
	exited := make(chan struct{})
	go func() { _ = recipe.Wait(); close(exited) }()
	t.Cleanup(func() {
		if len(liveMembers(t, pgid)) > 0 {
			_ = syscall.Kill(-pgid, syscall.SIGKILL)
		}
		<-exited
	})
	waitUntil := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(testWaitLimit); !cond(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
		}
	}
	waitUntil("the recipe to start", func() bool { return fileExists(ready) })

	g, err := verifyGroup(pgid, token)
	if err != nil || g == nil {
		t.Fatalf("verifyGroup = %v, %v; want the group", g, err)
	}
	if err := g.signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	<-exited
	waitUntil("the child to be alone and show no token", func() bool {
		return len(liveMembers(t, pgid)) == 1 && !pgidHasToken(pgid, token)
	})
	time.Sleep(300 * time.Millisecond) // the late look

	if live, err := g.look(); err != nil || !live {
		t.Fatalf("look = %v, %v; want the child the shell left behind", live, err)
	}
	if err := g.signal(syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitUntil("the child the shell left behind to be killed", func() bool {
		return len(liveMembers(t, pgid)) == 0
	})
}

// A process's start time and startClock are compared, so they must be the
// same clock in the same unit.
func TestStartClockIsTheClockOfStartTimes(t *testing.T) {
	const slack = 20_000 // two of Linux's ticks
	before := startClock()
	pgid := startGroup(t, "sleep 600\nexit $?", false)
	after := startClock()
	for _, m := range liveMembers(t, pgid) {
		if m.pid == pgid && (m.started+slack < before || m.started > after+slack) {
			t.Fatalf("started at %d, want between %d and %d", m.started, before, after)
		}
	}
}
