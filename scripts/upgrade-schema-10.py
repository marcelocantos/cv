#!/usr/bin/env python3
# Copyright 2026 The cv Authors
# SPDX-License-Identifier: Apache-2.0
"""The cutover to ledger schema 10, one step at a time.

docs/upgrade-schema-10.md is the runbook; this is its steps as commands.
Without --apply a step only reads and says what it would do. With --apply
it does the step, and stops at the first thing that is not as the runbook
expects.

What this script never does: it deletes nothing, moves nothing and
overwrites nothing. It installs no binary (scripts/install-signed-cv.sh and
brew do that) and it does not roll back (the runbook gives the commands, for
a person to run). What --apply may do: stop and start the launchd agents,
copy the ledger and the registry into a backup directory that must not
exist yet, run the new cv once so that it migrates the ledger, and start,
resume and cancel one throwaway job.

    upgrade-schema-10.py [options] STEP

    stage     the staged binaries are there, and are not the installed ones
    drain     no job is running or queued (pause submissions first)
    stop      stop cvd, cv-observe and cv-jobfacts
    backup    copy the ledger and the registry to --backup
    switch    every cv entry point is the staged cv; migrate; a harmless job
    publish   start cvd and cv-jobfacts; the feed is level
    drill     a throwaway job through a missed resume (drill start|miss|check)
    status    where the cutover stands (always read-only)

--state DIR runs against another state home than the machine's own, for a
rehearsal: launchd is then left alone, and the steps say what to start and
stop by hand.
"""

import argparse
import json
import os
import re
import shutil
import sqlite3
import subprocess
import sys
import time
from pathlib import Path

SCHEMA_OLD, SCHEMA_NEW = 9, 10
AGENTS = ["com.marcelocantos.cvd", "com.marcelocantos.cv-observe", "com.marcelocantos.cv-jobfacts"]
LAUNCH_TIMEOUT = 30
LAUNCH_POLL = 0.25
DOMAIN = f"gui/{os.getuid()}"


def launchctl(*args, deadline, missing_ok=False):
    remaining = deadline - time.monotonic()
    try:
        result = subprocess.run(["launchctl", *args], capture_output=True, text=True,
                                timeout=max(0, remaining))
    except subprocess.TimeoutExpired:
        die(f"launchctl {' '.join(args)} timed out within the {LAUNCH_TIMEOUT}s transition")
    if result.returncode:
        if missing_ok and "Could not find service" in result.stderr:
            return None
        die(f"launchctl {' '.join(args)} failed: {result.stderr.strip()}")
    return result.stdout


def agent_state(label, deadline):
    # None means unloaded. A timer may be loaded without a running process.
    info = launchctl("print", f"{DOMAIN}/{label}", deadline=deadline, missing_ok=True)
    if info is None:
        return None
    match = re.search(r"^\s*pid = ([1-9][0-9]*)$", info, re.MULTILINE)
    return int(match[1]) if match else 0


def wait_agent(label, deadline, *, stopping, pid=0):
    # bootout can return before the label disappears. Remember the process
    # even if launchd drops the label before the process exits.
    pids = {pid} if pid else set()
    while True:
        current = agent_state(label, deadline)
        if stopping:
            if current:
                pids.add(current)
            for old in list(pids):
                try:
                    os.kill(old, 0)  # existence check only
                except ProcessLookupError:
                    pids.remove(old)
                except PermissionError:
                    pass  # still alive
            if current is None and not pids:
                return
            pending = f"bootout (loaded={current is not None}, remaining pids={sorted(pids)})"
        else:
            if current or (current == 0 and label == "com.marcelocantos.cv-observe"):
                return
            pending = "bootstrap (waiting for launchd to load and start the agent)"
        remaining = deadline - time.monotonic()
        if remaining > 0:
            time.sleep(min(LAUNCH_POLL, remaining))
        if time.monotonic() >= deadline:
            die(f"{label}: timed out after {LAUNCH_TIMEOUT}s waiting for {pending}")


def die(msg):
    print(f"upgrade-schema-10: STOP: {msg}", file=sys.stderr)
    sys.exit(1)


def say(msg):
    print(msg, flush=True)


class Cutover:
    def __init__(self, args):
        self.args = args
        self.apply = args.apply
        self.private = args.state is not None
        home = Path.home()
        if self.private:
            self.state = Path(args.state).resolve()
        elif os.environ.get("CV_STATE_HOME"):
            die("CV_STATE_HOME is set: pass --state for a rehearsal, or unset it for the machine's own state")
        else:
            self.state = home / ".local" / "state" / "cv"
        self.ledger = self.state / "ledger.db"
        self.jobs = self.state / "jobs"
        self.feed_db = self.state / "jobfacts.db"
        self.stage = Path(args.stage).resolve() if args.stage else None
        # Every place a cv is run from. A rehearsal has one: the old cv it
        # was given.
        if self.private:
            self.entry_points = [Path(p).resolve() for p in (args.cv or [])]
        else:
            found = [home / ".local" / "bin" / "cv", Path("/opt/homebrew/bin/cv")]
            for d in os.environ.get("PATH", "").split(":"):
                if d:
                    found.append(Path(d) / "cv")
            found += [Path(p) for p in (args.cv or [])]
            seen, self.entry_points = set(), []
            for p in found:
                if p.exists() and str(p) not in seen:
                    seen.add(str(p))
                    self.entry_points.append(p)

    # -- reading -----------------------------------------------------------

    def env(self):
        env = {k: v for k, v in os.environ.items() if not k.startswith(("T3CODE_", "CV_JOB"))}
        env.pop("CV_STATE_HOME", None)
        if self.private:
            env["CV_STATE_HOME"] = str(self.state)
            env.pop("CV_DAEMON_SOCKET", None)
        return env

    def run(self, argv, check=True, timeout=300):
        r = subprocess.run([str(a) for a in argv], env=self.env(), capture_output=True, text=True, timeout=timeout)
        if check and r.returncode != 0:
            die(f"{' '.join(str(a) for a in argv)} exited {r.returncode}: {(r.stderr or r.stdout).strip()[:400]}")
        return r

    def version(self, binary):
        r = self.run([binary, "--version"], check=False)
        return (r.stdout or r.stderr).strip() or f"(exit {r.returncode})"

    def schema(self, path=None):
        path = path or self.ledger
        if not path.exists():
            return None
        db = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=30)
        try:
            return db.execute("PRAGMA user_version").fetchone()[0]
        finally:
            db.close()

    def count(self, path, sql):
        db = sqlite3.connect(f"file:{path}?mode=ro", uri=True, timeout=30)
        try:
            return db.execute(sql).fetchone()[0]
        finally:
            db.close()

    def staged(self, name):
        if not self.stage:
            die("pass --stage DIR, the directory holding the new cv and cv-jobfacts")
        p = self.stage / name
        if not (p.is_file() and os.access(p, os.X_OK)):
            die(f"{p} is not there, or cannot be run")
        return p

    def a_cv(self):
        """A cv that can read the ledger as it is now: the staged version
        once the ledger is migrated, and the installed one before."""
        new = self.version(self.stage / "cv") if self.stage and (self.stage / "cv").exists() else None
        if self.schema() == SCHEMA_NEW:
            for p in self.entry_points:
                if new is None or self.version(p) == new:
                    return p
            return self.staged("cv")
        for p in self.entry_points:
            if self.version(p) != new:
                return p
        die("no installed cv was found that reads the ledger at its present schema (pass --cv PATH)")

    def unfinished(self, cv):
        jobs = json.loads(self.run([cv, "-status", "-json"]).stdout or "[]")
        return [j for j in jobs if j.get("state") == "running"]

    def loaded(self, label):
        return agent_state(label, time.monotonic() + LAUNCH_TIMEOUT) is not None

    # -- steps -------------------------------------------------------------

    def step_status(self):
        say(f"state home      {self.state}{'  (rehearsal: launchd is left alone)' if self.private else ''}")
        say(f"ledger schema   {self.schema()}  (cv 0.37.0 writes {SCHEMA_OLD}; the new cv writes {SCHEMA_NEW})")
        for p in self.entry_points:
            say(f"cv entry point  {p}  ->  {self.version(p)}")
        if self.stage:
            for name in ("cv", "cv-jobfacts"):
                p = self.stage / name
                say(f"staged          {p}  ->  {self.version(p) if p.exists() else 'MISSING'}")
        if not self.private:
            for label in AGENTS:
                say(f"launchd         {label}: {'loaded' if self.loaded(label) else 'not loaded'}")
        if self.feed_db.exists():
            try:
                row = sqlite3.connect(f"file:{self.feed_db}?mode=ro", uri=True, timeout=30).execute(
                    "SELECT state, detail, level FROM feed WHERE id = 1").fetchone()
                age = f"{(time.time() * 1000 - row[2]) / 1000:.0f} s ago" if row and row[2] else "never"
                say(f"feed            {row[0] if row else 'no row'} {('(' + row[1] + ')') if row and row[1] else ''} level written {age}")
            except sqlite3.Error as e:
                say(f"feed            jobfacts.db cannot be read: {e}")
        else:
            say("feed            no jobfacts.db")

    def step_stage(self):
        new_cv, new_jf = self.staged("cv"), self.staged("cv-jobfacts")
        say(f"staged cv           {self.version(new_cv)}")
        say(f"staged cv-jobfacts  {self.version(new_jf)}")
        same = [p for p in self.entry_points if self.version(p) == self.version(new_cv)]
        if same and self.schema() != SCHEMA_NEW:
            die(f"{same[0]} is already the staged version and the ledger is still at schema {self.schema()}: "
                "an entry point was switched before the cutover")
        say("ok: the binaries are staged, and nothing installed has been switched")

    def step_drain(self):
        cv = self.a_cv()
        running = self.unfinished(cv)
        keep = set(self.args.publisher_job or [])
        others = [j for j in running if j["id"] not in keep]
        for j in running:
            mark = "  (the publisher: stopped in the next step)" if j["id"] in keep else ""
            say(f"running: job {j['id']}  {j.get('label', '')}{mark}")
        pools = self.run([cv, "-pools"], check=False).stdout.strip()
        if pools:
            say("pools:\n" + pools)
        if others:
            die(f"{len(others)} job(s) still running. Submissions are paused by telling whoever submits; "
                "wait for these, or cancel them with the installed cv, then run this step again")
        say("ok: nothing is running")

    def step_stop(self):
        if self.private:
            say("rehearsal: stop the cvd and cv-jobfacts you started for this state home, by hand")
        for job in self.args.publisher_job or []:
            cv = self.a_cv()
            say(f"{'cancelling' if self.apply else 'would cancel'} the publisher's job {job} with {cv}")
            if self.apply:
                self.run([cv, "-cancel", job], check=False)
        if not self.private:
            deadline = time.monotonic() + LAUNCH_TIMEOUT
            stopping = {}
            for label in AGENTS:
                pid = agent_state(label, deadline)
                if pid is None:
                    say(f"{label}: not loaded")
                    continue
                say(f"{'stopping' if self.apply else 'would stop'} {label} (launchctl bootout)")
                if self.apply:
                    launchctl("bootout", f"{DOMAIN}/{label}", deadline=deadline)
                    stopping[label] = pid
            for label, pid in stopping.items():
                wait_agent(label, deadline, stopping=True, pid=pid)
        if self.apply:
            sock = self.state / "cvd.sock"
            say(f"ok: stopped{'' if not sock.exists() else f'  (note: {sock} is still there; a stopped cvd leaves none)'}")

    def step_backup(self):
        if not self.args.backup:
            die("pass --backup DIR, a directory that does not exist yet")
        dest = Path(self.args.backup).resolve()
        if dest.exists():
            die(f"{dest} exists: a backup is never written over another")
        if self.schema() != SCHEMA_OLD:
            die(f"the ledger is at schema {self.schema()}, not {SCHEMA_OLD}: this is not a pre-migration backup")
        n_jobs = sum(1 for e in self.jobs.iterdir() if e.is_dir()) if self.jobs.exists() else 0
        leases = self.count(self.ledger, "SELECT COUNT(*) FROM lease")
        size = int(subprocess.run(["du", "-sk", str(self.jobs)], capture_output=True, text=True).stdout.split()[0]) if n_jobs else 0
        free = shutil.disk_usage(dest.parent if dest.parent.exists() else Path.home()).free // 1024
        say(f"ledger: schema {SCHEMA_OLD}, {leases} leases; registry: {n_jobs} jobs, {size // 1024} MB; free at the backup: {free // 1024} MB")
        if not self.apply:
            say(f"would copy {self.ledger} (and -wal, -shm) and {self.jobs} to {dest}")
            return
        if free < size + 1024 * 100 and os.stat(self.state).st_dev != os.stat(dest.parent).st_dev:
            die("not enough room for the backup")
        dest.mkdir(parents=True)
        # The ledger twice: SQLite's own backup, which is one consistent
        # database whatever was in the -wal, and the files as they are.
        src = sqlite3.connect(f"file:{self.ledger}?mode=ro", uri=True, timeout=60)
        out = sqlite3.connect(dest / "ledger.backup.db")
        src.backup(out)
        out.close()
        src.close()
        (dest / "files").mkdir()
        for name in ("ledger.db", "ledger.db-wal", "ledger.db-shm", "jobfacts.db", "jobfacts.db-wal", "jobfacts.db-shm"):
            if (self.state / name).exists():
                shutil.copy2(self.state / name, dest / "files" / name)
        if n_jobs:
            # -c clones on APFS, so a 12 GB registry on the same volume is
            # copied in seconds and takes no room until either side changes.
            r = subprocess.run(["cp", "-Rpc", str(self.jobs), str(dest / "jobs")], capture_output=True, text=True)
            if r.returncode != 0:
                r = subprocess.run(["cp", "-Rp", str(self.jobs), str(dest / "jobs")], capture_output=True, text=True)
            if r.returncode != 0:
                die(f"copying the registry: {r.stderr.strip()[:300]}")
        got_schema = self.schema(dest / "ledger.backup.db")
        got_leases = self.count(dest / "ledger.backup.db", "SELECT COUNT(*) FROM lease")
        got_jobs = sum(1 for e in (dest / "jobs").iterdir() if e.is_dir()) if n_jobs else 0
        if (got_schema, got_leases, got_jobs) != (SCHEMA_OLD, leases, n_jobs):
            die(f"the backup does not match: schema {got_schema}, {got_leases} leases, {got_jobs} jobs")
        (dest / "README").write_text(
            f"cv state before the migration to ledger schema {SCHEMA_NEW}, taken {time.strftime('%Y-%m-%d %H:%M:%S %z')}\n"
            f"from {self.state}. ledger.backup.db is SQLite's backup of ledger.db (schema {SCHEMA_OLD}, {leases} leases);\n"
            f"files/ holds the database files as they were; jobs/ is the registry ({n_jobs} jobs).\n"
            "Rolling back: docs/upgrade-schema-10.md, \"Rolling back\".\n")
        say(f"ok: backed up to {dest} (schema {got_schema}, {got_leases} leases, {got_jobs} jobs)")

    def step_switch(self):
        new_cv = self.staged("cv")
        want = self.version(new_cv)
        old = [p for p in self.entry_points if self.version(p) != want]
        if self.private:
            say(f"rehearsal: the old cv ({', '.join(str(p) for p in old) or 'none given'}) stands for the installed one; the staged cv is used from here on")
            cv = new_cv
        else:
            for p in self.entry_points:
                say(f"{p}  ->  {self.version(p)}")
            if old:
                die(f"{len(old)} cv entry point(s) are not the staged cv ({want}): {', '.join(str(p) for p in old)}. "
                    "Install it at each (scripts/install-signed-cv.sh for ~/.local/bin/cv; brew upgrade, or brew unlink cv, "
                    "for /opt/homebrew/bin/cv), then run this step again. A cv 0.37.0 left on any PATH fails every job that reaches it")
            cv = self.entry_points[0]
        before = self.schema()
        if before not in (SCHEMA_OLD, SCHEMA_NEW):
            die(f"the ledger is at schema {before}; this runbook is for {SCHEMA_OLD} -> {SCHEMA_NEW}")
        if not self.apply:
            say(f"would run {cv} -status (which migrates the ledger from {before} to {SCHEMA_NEW}), then a harmless job")
            return
        if before == SCHEMA_OLD and not self.args.backup:
            die("pass --backup DIR (the backup taken in the last step): the ledger is not migrated without one")
        if before == SCHEMA_OLD and self.schema(Path(self.args.backup) / "ledger.backup.db") != SCHEMA_OLD:
            die(f"{self.args.backup} does not hold a schema-{SCHEMA_OLD} backup of the ledger")
        self.run([cv, "-status"])
        if self.schema() != SCHEMA_NEW:
            die(f"after the new cv ran, the ledger is at schema {self.schema()}")
        reserved = self.count(self.ledger, "SELECT COUNT(*) FROM job_id")
        say(f"migrated: schema {SCHEMA_NEW}; {reserved} id(s) reserved so far (ids from before have none)")
        r = self.run([cv, "-d", "-no-notify", "-label", "schema-10 cutover: harmless job", "--", "true"])
        job = r.stdout.strip().split()[-1]
        self.run([cv, "-wait", job], check=False)
        st = json.loads(self.run([cv, "-status", "-json", job]).stdout)[0]
        if st.get("state") != "done" or not st.get("uid"):
            die(f"the harmless job {job} is {st.get('state')} with uid {st.get('uid')!r}; want done, with a uid")
        say(f"ok: job {job} ran and passed, as {st['uid']}")

    def step_publish(self):
        if self.schema() != SCHEMA_NEW:
            die(f"the ledger is at schema {self.schema()}: run the switch step first")
        if self.private:
            say(f"rehearsal: start it by hand:  {self.staged('cv-jobfacts')} -cv {self.staged('cv')} -state {self.state}")
        else:
            deadline = time.monotonic() + LAUNCH_TIMEOUT
            for label in ("com.marcelocantos.cvd", "com.marcelocantos.cv-jobfacts", "com.marcelocantos.cv-observe"):
                plist = Path.home() / "Library" / "LaunchAgents" / f"{label}.plist"
                if agent_state(label, deadline) is not None:
                    say(f"{label}: loaded")
                elif not plist.exists():
                    say(f"{label}: no {plist} (deploy/{label}.plist is its template)")
                    if label != "com.marcelocantos.cv-observe":
                        die(f"install {plist} first")
                    continue
                else:
                    say(f"{'starting' if self.apply else 'would start'} {label} (launchctl bootstrap)")
                    if self.apply:
                        launchctl("bootstrap", DOMAIN, str(plist), deadline=deadline)
                if self.apply:
                    wait_agent(label, deadline, stopping=False)
        if not self.apply:
            say("would then wait for jobfacts.db to say the feed is level")
            return
        deadline, row = time.time() + self.args.wait, None
        while time.time() < deadline:
            if self.feed_db.exists():
                try:
                    row = sqlite3.connect(f"file:{self.feed_db}?mode=ro", uri=True, timeout=30).execute(
                        "SELECT state, detail FROM feed WHERE id = 1").fetchone()
                except sqlite3.Error:
                    row = None
                if row and row[0] == "level":
                    rows = self.count(self.feed_db, "SELECT COUNT(*) FROM job")
                    say(f"ok: the feed is level, with {rows} job row(s)")
                    return
            time.sleep(1)
        die(f"the feed is not level after {self.args.wait} s: {row}. See ~/.local/var/log/cv-jobfacts.log")

    def feed_row(self, job):
        """What jobfacts.db says: the feed's state, and the job's row."""
        if not self.feed_db.exists():
            return "no jobfacts.db (is cv-jobfacts running?)", None
        try:
            db = sqlite3.connect(f"file:{self.feed_db}?mode=ro", uri=True, timeout=30)
        except sqlite3.Error as e:
            return f"jobfacts.db cannot be opened: {e}", None
        try:
            feed = db.execute("SELECT state FROM feed WHERE id = 1").fetchone()
            row = db.execute("SELECT state, exit_code, attempt, uid FROM job WHERE id = ?", (int(job),)).fetchone()
            return (feed[0] if feed else None), row
        except sqlite3.Error as e:
            return f"jobfacts.db cannot be read: {e}", None
        finally:
            db.close()

    def await_row(self, job, want):
        deadline, got = time.time() + self.args.wait, None
        while time.time() < deadline:
            got = self.feed_row(job)
            if got[0] == "level" and got[1] and tuple(got[1][:3]) == want:
                return got[1]
            time.sleep(0.5)
        die(f"the feed says {got} of job {job}; want level, and {want}")

    def step_drill(self):
        cv = self.staged("cv") if self.private else self.entry_points[0]
        flag = self.state / "schema-10-drill.fail"
        note = self.state / "schema-10-drill.job"
        part = self.args.part
        if part == "start":
            if not self.apply:
                say("would start a throwaway job that passes, and wait for the feed to say so")
                return
            if self.feed_row(0)[0] != "level":
                die(f"the feed is not level ({self.feed_row(0)[0]}): run the publish step first")
            if flag.exists() or note.exists():
                die(f"{flag} or {note} is there from an earlier drill: remove them by hand first")
            r = self.run([cv, "-d", "-no-notify", "-label", "schema-10 cutover: drill", "--", "sh", "-c", f"test ! -e '{flag}'"])
            job = r.stdout.strip().split()[-1]
            self.run([cv, "-wait", job], check=False)
            row = self.await_row(job, ("done", 0, 1))
            note.write_text(job + "\n")
            say(f"ok: job {job} passed and the feed says done, attempt 1, uid {row[3]}")
            say(f"NOW: make a card that waits for cv job {job} and see it say “passed”. Then stop cv-jobfacts and run: drill miss")
        elif part == "miss":
            job = note.read_text().strip() if note.exists() else die("no drill is under way: run drill start")
            if not self.apply:
                say(f"would resume job {job} so that it fails, with cv-jobfacts stopped")
                return
            if not self.private and self.loaded("com.marcelocantos.cv-jobfacts"):
                die("cv-jobfacts is still loaded: stop it first (launchctl bootout), or the resume is not missed")
            flag.write_text("the drill's second launch fails while this is here\n")
            self.run([cv, "-resume", job])
            self.run([cv, "-wait", job], check=False)
            st = json.loads(self.run([cv, "-status", "-json", job]).stdout)[0]
            if st.get("state") != "failed":
                die(f"the resumed job {job} is {st.get('state')}, want failed")
            say(f"ok: job {job} was resumed and failed (attempt 2) with nobody publishing")
            say("NOW: start cv-jobfacts again and run: drill check")
        elif part == "check":
            job = note.read_text().strip() if note.exists() else die("no drill is under way: run drill start")
            row = self.await_row(job, ("failed", 1, 2))
            say(f"ok: the feed says job {job} failed (exit 1), attempt 2, uid {row[3]}")
            say(f"NOW: the card must say “cv job {job} … failed (exit 1)”, not “passed”. If it still says passed, do not re-enable")
            say(f"afterwards, by hand: remove {flag} and {note}")
        else:
            die("drill start, drill miss or drill check")


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("step", choices=["status", "stage", "drain", "stop", "backup", "switch", "publish", "drill"])
    ap.add_argument("part", nargs="?", help="for drill: start, miss or check")
    ap.add_argument("--apply", action="store_true", help="do the step; without it, only read and say")
    ap.add_argument("--stage", help="the directory holding the new cv and cv-jobfacts")
    ap.add_argument("--backup", help="where the pre-migration backup goes (must not exist), or is")
    ap.add_argument("--state", help="a state home other than the machine's own, for a rehearsal")
    ap.add_argument("--cv", action="append", help="another cv entry point to check (repeatable); with --state, the old cv")
    ap.add_argument("--publisher-job", action="append", help="the id of a cv job that runs cv-jobfacts (a trial feed), to cancel in the stop step")
    ap.add_argument("--wait", type=int, default=90, help="how long to wait for the feed, in seconds")
    args = ap.parse_args()
    c = Cutover(args)
    if args.step == "status":
        c.apply = False
    say(f"== {args.step}{' ' + args.part if args.part else ''}: {'APPLY' if c.apply else 'dry run'}, state home {c.state}")
    getattr(c, "step_" + args.step)()


if __name__ == "__main__":
    main()
