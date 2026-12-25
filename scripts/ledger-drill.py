#!/usr/bin/env python3
# Copyright 2026 The cv Authors
# SPDX-License-Identifier: Apache-2.0
"""Mutation drill for the ledger (ledger.go).

Plants one fault at a time in ledger.go, runs the tests, and reports which
named tests fail. A fault that no test catches means the property it breaks
is not being checked. The file is restored after each fault, and on any
exit.

Each fault is tagged with the property it breaks:

  P1  a pool never has more holders than its size
  P2  a holder keeps its slot by renewing; a dead one loses it in 30 s
  P3  a lapsed lease is never renewed
  P4  admission is by priority, then arrival, and waiting raises priority
  P5  no row is deleted and an ended row never changes
  P6  sleep lapses nothing; a reboot lapses everything
  P7  retries pause at random under a doubling ceiling, never past expiry
  P8  lapsed exclusive holders are killed, and reused PIDs are never killed
  P9  a detached job releases its lease immediately on exit
  P10 a higher-priority waiter preempts a [preempt: kill] holder
  P11 a submitted job is launched exactly once, even if its launcher dies
  P12 a pool head short of capacity lets others pass, keeps its place and
      is not starved

Usage: ledger-drill.py <repository root> [property ...]
Exit status: 0 if every fault was caught, 1 if one was missed, 2 if a
fault no longer applies to the source (the drill needs updating).
"""
import os
import re
import subprocess
import sys

wt = sys.argv[1]

UNIT = ["go", "test", ".", "-count=1", "-timeout", "30m"]
BIN_FAST = ["go", "test", "./cmd/cv", "-short", "-count=1", "-run", "Pool|Priority|Waiters|Load"]
BIN_JOB_FAST = ["go", "test", "./cmd/cv", "-short", "-count=1", "-run", "TestJobLeaseIsReleasedImmediatelyOnExitAndUsesNoFlockFile"]
BIN_PREEMPT_FAST = ["go", "test", "./cmd/cv", "-short", "-count=1", "-run", "TestPreemptKillYieldsPoolToHigherPriorityAndRequeues"]
def bin_slow(name): return ["go", "test", "./cmd/cv", "-count=1", "-timeout", "30m", "-run", name]
LAUNCH = ["go", "test", ".", "-count=1", "-timeout", "30m", "-run", "Launch|Rescuers|Attempt|Waiter|Retried|CountedTooEarly|SinceFinished"]
KILL = ["go", "test", ".", "-count=1", "-timeout", "30m", "-run", "TestVerifiedKill|TestAVerifiedGroup|TestAGroupWithOnly|TestAChildForked"]
YIELD = ["go", "test", ".", "-count=1", "-timeout", "30m", "-run", "TestAPoolHead|TestWaitersShortOfCapacity|TestAPoolRuleWithNeeds|TestALapsedCapacityWaiter"]

# (property, fault, [(relpath, old, new)], [commands])
FAULTS = [
 ("P1", "admission ignores the pool's size",
  [("ledger.go", "if free := size - holders; free > 0 {", "if free := size - holders + 1000; free > 0 {")], [UNIT, BIN_FAST]),
 ("P2", "a holder never renews",
  [("ledger.go", "due := time.NewTimer(h.ledger.jittered(leaseRenewAfter))", "due := time.NewTimer(time.Hour + h.ledger.jittered(leaseRenewAfter))")],
  [bin_slow("TestALongRecipeKeepsItsSlotPastOneLeaseTerm")]),
 ("P2", "a lease runs for 60 s, not 30 s",
  [("ledger.go", "leaseTTL = 30 * time.Second", "leaseTTL = 60 * time.Second")], [bin_slow("TestPoolSlotIsFreedWhenItsHolderIsKilled")]),
 ("P3", "renewal revives a lapsed lease",
  [("ledger.go", "res, err := tx.Exec(`UPDATE lease SET expires_up_ms = ? WHERE id = ? AND `+leaseCounts,",
    "res, err := tx.Exec(`UPDATE lease SET expires_up_ms = ? WHERE id = ? AND ended_at IS NULL AND boot_id = ? AND ? > 0`,")], [UNIT]),
 ("P4", "admission ignores priority",
  [("ledger.go", "waiter{id, priority + (now-queued)/agingInterval.Milliseconds()}", "waiter{id, 0*priority + 0*(now-queued)}")], [UNIT, BIN_FAST]),
 ("P4", "equal priorities are served latest first",
  [("ledger.go", "return waiters[i].id < waiters[j].id", "return waiters[i].id > waiters[j].id")], [UNIT, BIN_FAST]),
 ("P4", "waiting does not raise priority",
  [("ledger.go", "waiter{id, priority + (now-queued)/agingInterval.Milliseconds()}", "waiter{id, priority + 0*(now-queued)}")], [UNIT]),
 ("P4", "a waiter's lease is never renewed",
  [("ledger.go", "if expires-now <= (leaseTTL - leaseRenewAfter).Milliseconds() {", "if expires-now <= -1 {")], [UNIT]),
 ("P5", "the schema allows deleting a lease",
  [("ledger.go", "CREATE TRIGGER lease_never_deleted BEFORE DELETE ON lease\nBEGIN\n    SELECT RAISE(ABORT, 'lease rows are never deleted');\nEND;\n", "")], [UNIT]),
 ("P5", "ending a lease deletes its row",
  [("ledger.go", "CREATE TRIGGER lease_never_deleted BEFORE DELETE ON lease\nBEGIN\n    SELECT RAISE(ABORT, 'lease rows are never deleted');\nEND;\n", ""),
   ("ledger.go", "_, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`,\n\t\t\twall, endLapsed, id)",
    "_, err := tx.Exec(`DELETE FROM lease WHERE ? <> '' AND ? <> '' AND id = ?`,\n\t\t\twall, endLapsed, id)")], [UNIT]),
 ("P5", "an ended lease is rewritten when ended again",
  [("ledger.go", "CREATE TRIGGER lease_ended_is_final BEFORE UPDATE ON lease\nWHEN old.ended_at IS NOT NULL\nBEGIN\n    SELECT RAISE(ABORT, 'an ended lease does not change');\nEND;\n", ""),
   ("ledger.go", "_, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`,",
    "_, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ?`,")], [UNIT]),
 ("P6", "the time of day decides expiry",
  [("ledger.go", "func (l *Ledger) uptimeMS() int64 { return l.clock.Uptime().Milliseconds() }",
    "func (l *Ledger) uptimeMS() int64 { return l.clock.Wall().UnixMilli() }")], [UNIT]),
 ("P6", "the boot id is ignored",
  [("ledger.go", "const leaseCounts = `ended_at IS NULL AND boot_id = ? AND expires_up_ms > ?`",
    "const leaseCounts = `ended_at IS NULL AND ? <> '' AND expires_up_ms > ?`")], [UNIT]),
 ("P7", "a retry may sleep past the expiry",
  [("ledger.go", "\t\tif pause > left-finalAttemptMargin {\n\t\t\tpause = left - finalAttemptMargin\n\t\t}\n", "")], [UNIT]),
 ("P7", "the retry ceiling never doubles",
  [("ledger.go", "\t\tif ceiling *= 2; ceiling > backoffCap {\n\t\t\tceiling = backoffCap\n\t\t}\n\t}\n}\n\n// write runs", "\t}\n}\n\n// write runs")], [UNIT]),
 ("P7", "retry pauses are not random",
  [("ledger.go", "pause := time.Duration(l.rand() * float64(ceiling))", "pause := ceiling / 2")], [UNIT]),
 ("P7", "regular intervals are not jittered",
  [("ledger.go", "return d + time.Duration((2*l.rand()-1)*scheduleJitter*float64(d))", "return d")], [UNIT]),
 ("P8", "exclusive admission ignores stalled lapsed holders",
  [("ledger.go", "\t\t\t\tif size == 1 {\n", "\t\t\t\tif size == -1 {\n")], [UNIT]),
 ("P8", "verified kill skips token check and kills reused PIDs",
  [("proc_unix.go", "\tif !g.tokenIn(members) {\n\t\treturn nil, nil\n\t}\n", "")], [KILL]),
 ("P8", "a group verified once is trusted after its id is reused",
  [("proc_unix.go", "if !anyLive(members) || !g.sameAs(members) {", "if !anyLive(members) {")], [KILL]),
 ("P8", "what outlives a recipe's shell without showing the token is spared",
  [("proc_unix.go", "if known || g.tokenIn(members) {\n\t\treturn true\n\t}\n", "if g.tokenIn(members) {\n\t\treturn true\n\t} else if true {\n\t\treturn false\n\t}\n")], [KILL]),
 ("P8", "how late cv looks decides whose child it finds",
  [("proc_unix.go", "return m.started <= g.seen+uint64(groupForkGap.Microseconds())", "return m.started > 0 && startClock() <= g.seen+250_000")], [KILL]),
 ("P8", "a process started long after the last look is taken for the group's child",
  [("proc_unix.go", "return m.started <= g.seen+uint64(groupForkGap.Microseconds())", "return m.started > 0")], [KILL]),
 ("P8", "a group with only unreaped members counts as running",
  [("proc_unix.go", "return !m.dead })\n}\n\n// sameAs", "return true })\n}\n\n// sameAs")], [KILL]),
 ("P9", "detached job fails to release its lease on exit",
  [("job.go", "\t\tif lease != nil {\n\t\t\t_ = lease.Release()\n\t\t}\n\t\tif ledger != nil {\n\t\t\t// When cancelled",
    "\t\tif lease == nil {\n\t\t\t_ = lease.Release()\n\t\t}\n\t\tif ledger != nil {\n\t\t\t// When cancelled")], [BIN_JOB_FAST]),
 ("P10", "higher-priority waiter does not preempt [preempt: kill] holder",
  [("ledger.go", "WHERE pool = ? AND state = ? AND preempt = 'kill' AND preempt_action = '' AND priority < ? AND ",
    "WHERE pool = ? AND state = ? AND preempt = 'never_match' AND preempt_action = '' AND priority < ? AND ")], [BIN_PREEMPT_FAST]),
 ("P11", "a launch does not check the attempt it claims",
  [("ledger.go", "if launches != req.Attempt-1 {", "if false {")], [LAUNCH]),
 ("P11", "a waiter does not start a job nobody started",
  [("job.go", "_, cmd, _, err := launchNeverStarted(exe, id)", "var cmd *exec.Cmd; var err error; _ = exe")], [LAUNCH]),
 ("P11", "a retried start does not start the job its first launcher claimed",
  [("job.go", "return launchNeverStarted(args.Exe, owner)", "return &Job{ID: owner}, nil, 0, nil")], [LAUNCH]),
 ("P11", "a resume of interrupted jobs ignores what it finds",
  [("job.go", "if onlyInterrupted && st.State != JobInterrupted {", "if false {")], [LAUNCH]),
 ("P11", "a job started by a rescuer drops its notice",
  [("job.go", "if attempt == 1 && readJSONFile(notifyPath, &notify) == nil {", "if attempt == -1 && readJSONFile(notifyPath, &notify) == nil {")], [LAUNCH]),
 ("P12", "a head short of capacity still counts against the free slots",
  [("ledger.go", "if _, ok := yields[waiter]; !ok {", "if _, ok := yields[waiter]; !ok || true {")], [YIELD]),
 ("P12", "a head lets others pass at once, without the grace time",
  [("ledger.go", "const poolTurnGrace = defaultCapacityMaxAge", "const poolTurnGrace = 0 * defaultCapacityMaxAge")], [YIELD]),
 ("P12", "a head still lets others pass when the pool frees again",
  [("ledger.go", "turnSinceMS = 0\n\t\t\tif err := record(poolWait{}); err != nil {", "if err := error(nil); err != nil {")], [YIELD]),
 ("P12", "a head lets others pass while capacity drains for it",
  [("ledger.go", "yields := !cw.draining && ", "yields := ")], [YIELD]),
 ("P12", "a head preempts the job it let pass",
  [("ledger.go", "passed = passed || yields", "passed = false")], [YIELD]),
 ("P12", "jobs passing a head use up its drain windows",
  [("ledger.go", "w.drainFromMS = resumeDrain(w.drainFromMS, w.seenMS, now)", "resumeDrain(0, 0, 0)")], [YIELD]),
 ("P12", "a job that takes the last slot leaves a head letting others pass",
  [("ledger.go", "if free > 1 {", "if free > 0 {")], [YIELD]),
 ("P12", "a head passed while a slot is free stops letting others pass",
  [("ledger.go", "if free > 1 {", "if free < 0 {")], [YIELD]),
 ("P12", "a passed head does not notice, so gets no new grace time",
  [("ledger.go", "if recorded.atTurn && !atTurn {", "if recorded.atTurn && !atTurn && false {")], [YIELD]),
 ("P12", "a head's own record undoes its being passed",
  [("ledger.go", "AND (NOT ? OR", "AND (NOT ? OR 1 OR")], [YIELD]),
 ("P12", "a lapsed capacity row is left out of the queue until the next visit",
  [("ledger.go", "if lapsed && err == nil {\n\t\tlease, _, err", "if lapsed && err == nil && false {\n\t\tlease, _, err"),
   ("ledger.go", "return nil, true, w.leave()", "w.draining = false\n\t\treturn nil, true, w.leave()")], [YIELD]),
]

# Optional property names after the root (`ledger-drill.py . P6 P7`) run
# only those properties' faults.
only = set(sys.argv[2:])
if only:
    FAULTS = [f for f in FAULTS if f[0] in only]

originals = {}
for _, _, edits, _ in FAULTS:
    for rel, _, _ in edits:
        if rel not in originals:
            originals[rel] = open(os.path.join(wt, rel)).read()

def restore_all():
    for rel, content in originals.items():
        open(os.path.join(wt, rel), "w").write(content)

caught = 0
try:
    for prop, fault, edits, cmds in FAULTS:
        restore_all()
        texts = dict(originals)
        for rel, old, new in edits:
            if old not in texts[rel]:
                print(f"DRILL BROKEN: {fault!r}: text to replace not found in {rel}: {old[:60]!r}"); sys.exit(2)
            texts[rel] = texts[rel].replace(old, new, 1)
        for rel, _, _ in edits:
            open(os.path.join(wt, rel), "w").write(texts[rel])
        failed, build_broken, timed_out = [], False, False
        for cmd in cmds:
            p = subprocess.run(cmd, cwd=wt, capture_output=True, text=True)
            out = p.stdout + p.stderr
            # Another process clearing the shared Go build cache mid-build
            # breaks the build for a reason that has nothing to do with the
            # fault: build once more.
            if "go-build" in out and "no such file or directory" in out and "[build failed]" in out:
                p = subprocess.run(cmd, cwd=wt, capture_output=True, text=True)
                out = p.stdout + p.stderr
            if "[build failed]" in out or "cannot use" in out:
                build_broken = True; print(out[-800:])
            # A suite that runs out of time panics without --- FAIL lines;
            # that says nothing about the fault, so it is not a miss.
            if "panic: test timed out" in out:
                timed_out = True; print(out[-800:])
            failed += re.findall(r"^--- FAIL: (\S+)", out, re.M)
        names = sorted(set(n for n in failed))
        if build_broken:
            verdict = "BUILD BROKEN"
        elif names:
            verdict = "CAUGHT"
        elif timed_out:
            verdict = "TIMED OUT"
        else:
            verdict = "MISSED"
        caught += verdict == "CAUGHT"
        print(f"{verdict:7} {prop} {fault}: {', '.join(names) or '-'}", flush=True)
finally:
    restore_all()
print(f"{caught}/{len(FAULTS)} faults caught")
sys.exit(0 if caught == len(FAULTS) else 1)
