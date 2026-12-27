# Upgrading to ledger schema 10

The cv that reserves job ids (docs/design/job-facts.md) writes ledger
schema 10. The migration is **one way**: it runs the first time a new cv
opens the ledger for anything but `-watch-jobs`, and from then on cv 0.37.0
and older refuse the ledger ("was written by a newer cv (schema 10, this cv
knows 9)"). An old cv left anywhere on a `PATH` then fails every job that
reaches it, and an old cvd cannot start or resume anything.

So this is a cutover, done in one sitting, in this order. Each step has a
check that must pass before the next. `scripts/upgrade-schema-10.py` is the
steps as commands: without `--apply` a step only reads and says what it
would do.

    scripts/upgrade-schema-10.py --stage DIR [--backup DIR] [--apply] STEP

What the script does not do, on purpose: it deletes, moves and overwrites
nothing; it installs no binary; and it does not roll back. Those are for a
person, with the commands below.

## What is switched

Every place a `cv` is run from, and the two programs that stay running:

| | On this machine |
|---|---|
| cv entry points | `~/.local/bin/cv` (signed, installed with `scripts/install-signed-cv.sh`) and `/opt/homebrew/bin/cv` (the Homebrew formula). Both are on the `PATH` cvd gives its jobs, Homebrew's first. |
| cvd | LaunchAgent `com.marcelocantos.cvd`: `~/.local/bin/cv -daemon -mcp 127.0.0.1:18748`. The MCP interface is the same process. |
| cv-observe | LaunchAgent `com.marcelocantos.cv-observe`: `~/.local/bin/cv -observe`, on a timer. |
| cv-jobfacts | Not installed as an agent before this. A trial copy may be running as a cv job (`cv -status` shows it, label "cv-jobfacts trial feed"); it is stopped in step 3 and replaced by the LaunchAgent `com.marcelocantos.cv-jobfacts` (`deploy/`). |
| readers | The Jevons service, which follows `jobfacts.sock`. It is switched in step 5, after the feed is level. |

`upgrade-schema-10.py status` lists them with their versions, the ledger's
schema and the feed's state. It is read-only.

## 1. Stage the binaries

Build or download the new `cv` and `cv-jobfacts` into one directory that is
on no `PATH` (the release archive holds both). Sign what will be installed
at `~/.local/bin/cv`. Install nothing yet.

    scripts/upgrade-schema-10.py --stage DIR stage

It fails if an installed cv is already the staged version while the ledger
is at schema 9: something was switched early.

## 2. Pause submissions and drain

There is no switch in cv that refuses submissions. Tell whoever submits
(the Overseer's workers, T3 threads, scheduled tasks) to stop, and wait for
what is running: a job started by 0.37.0 that is still running across the
migration keeps a 0.37.0 process holding the old ledger open.

    scripts/upgrade-schema-10.py --stage DIR [--publisher-job ID] drain

It lists what is running and fails until nothing is. `--publisher-job ID`
names the trial feed's job, which is stopped in the next step instead.
Jobs that will not finish are cancelled with the installed cv
(`cv -cancel ID`); they can be resumed afterwards.

## 3. Stop the old cvd and publisher; back up

    scripts/upgrade-schema-10.py --stage DIR [--publisher-job ID] --apply stop
    scripts/upgrade-schema-10.py --stage DIR --backup DIR --apply backup

`stop` cancels the trial feed's job with the old cv and boots out the
LaunchAgents. It waits up to 30 seconds for launchd to drop the labels
and for the processes it saw to exit. On the first live cutover launchd
still listed cvd two seconds after bootout returned. If the wait fails,
stop here and restore the old agents before reopening submissions.
Check again for new submissions and queued work before taking the backup.

`backup` copies the ledger and the registry into a
directory that must not exist yet, and checks the copy: the ledger twice
(SQLite's own backup, `ledger.backup.db`, and the files as they were), and
`jobs/` whole. The registry here is about 12 GB; on the same APFS volume it
is cloned (`cp -c`), which takes seconds and no room. It refuses a ledger
that is not at schema 9, so it cannot be taken after the migration by
mistake.

**This backup is the only way back.** Keep it until the new cv has been in
use for long enough that going back is no longer wanted.

## 4. Switch every cv entry point and the daemon together

Install the staged cv at every entry point, and cv-jobfacts beside it:

    CV_SIGN_IDENTITY=… scripts/install-signed-cv.sh DIR/cv      # ~/.local/bin/cv
    brew upgrade cv            # once the release is in the tap; it installs cv-jobfacts too
    # before a release: brew unlink cv, so that no 0.37.0 is left on a PATH,
    # and put cv-jobfacts where its LaunchAgent will run it from

Then:

    scripts/upgrade-schema-10.py --stage DIR --backup DIR --apply switch

It fails while any entry point still reports another version than the
staged cv. Then it runs the new cv once, which migrates the ledger; checks
that the schema is 10; and runs a harmless job (`true`) to its end, which
must be `done` and have a uid. It will not migrate without the backup from
step 3.

Jobs from before the migration keep their ids and their endings: the ledger
has no reservation for them, and their results (an exit code and a time)
and cancelled markers (an empty file) are read as they always were.

## 5. Start the publisher, confirm level, switch the reader, verify

Install `deploy/com.marcelocantos.cv-jobfacts.plist` in
`~/Library/LaunchAgents` (see its comment), then:

    scripts/upgrade-schema-10.py --stage DIR --apply publish

It allows 30 seconds for launchd to start cvd and cv-jobfacts and load
cv-observe (a timer, which may already be idle), then waits until `jobfacts.db`
says the feed is `level`. The first look at a registry of 11,000 jobs takes
a while on a loaded machine; `--wait SECONDS` (default 90) is how long it
is given.

Switch the Jevons service to the reader that goes with this cv
(docs/design/facts.md there). Then put one throwaway card through the case
this work exists for, a resume the publisher did not see:

    scripts/upgrade-schema-10.py --stage DIR --apply drill start

starts a job that passes and waits for the feed to say `done`, attempt 1.
Make a card that waits for that job, and see it say "passed". Then:

    launchctl bootout gui/$(id -u)/com.marcelocantos.cv-jobfacts
    scripts/upgrade-schema-10.py --stage DIR --apply drill miss
    launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.marcelocantos.cv-jobfacts.plist
    scripts/upgrade-schema-10.py --stage DIR --apply drill check

`drill miss` resumes the job so that it fails while nothing is publishing;
`drill check` waits for the feed to say `failed`, exit 1, attempt 2. **The
card must now say that the job failed (exit 1).** If it still says
"passed", the reader is not the new one: do not re-enable. Afterwards
remove the two `schema-10-drill.*` files the drill left in the state home
(it names them).

## 6. Re-enable

    scripts/upgrade-schema-10.py --stage DIR status

Every entry point at the new version, schema 10, the three agents loaded,
the feed level. Tell the submitters they can go on.

Two things to expect afterwards, neither a fault:

- A job from before the migration that is later removed (`cv -clean-jobs`)
  has the row `unknown` in the feed, not its ending: the ledger has no uid
  for its id, so nothing proves the launches it counts are that job's. A
  card that was told how such a job ended will say it cannot be followed.
  Jobs made after the migration keep their ending when cleaned.
- `cv -status` shows a job as interrupted, with a note, when its result or
  cancelled marker does not name the job and launch (a file written by
  hand, or by another job's process). It is not resumed with the
  interrupted jobs; `cv -resume ID` starts it again.

## Rolling back

Going back needs the backup from step 3, and loses every job submitted
since: their ids, their launches and their records exist only in the
migrated state. That is why steps 4 and 5 verify before step 6 re-enables.

There is no script for this: it replaces the machine's cv state, and each
command should be read before it is run.

1. Pause submissions and drain, as in step 2, with the new cv.
2. Stop the agents: `launchctl bootout gui/$(id -u)/LABEL` for
   `com.marcelocantos.cv-jobfacts`, `com.marcelocantos.cvd` and
   `com.marcelocantos.cv-observe`. Check that no `cv` process is left
   (`pgrep -lf 'cv -'`).
3. Put cv 0.37.0 back at every entry point (`brew` for
   `/opt/homebrew/bin/cv`; `scripts/install-signed-cv.sh` printed where it
   saved a rollback copy of `~/.local/bin/cv`). Remove the cv-jobfacts
   LaunchAgent's plist: 0.37.0 has no `-watch-jobs` for it to run.
4. Set the migrated state aside, whole, in a new directory beside it, and
   keep it: move `ledger.db`, `ledger.db-wal`, `ledger.db-shm`, `jobs`,
   `jobfacts.db*` out of `~/.local/state/cv/`. Do not delete it.
5. Put the backup in its place: `ledger.backup.db` as `ledger.db` (no
   `-wal` or `-shm` with it), and `jobs/` as `jobs`.
6. `cv -status` with 0.37.0 must list the jobs as they were before the
   cutover. Start cvd and cv-observe.
7. Readers: the Jevons service's cards that name a job made since the
   cutover will say that it cannot be followed, which is true. Ids handed
   out since the cutover will be handed out again by the restored ledger;
   a reader tells the new job from the old by its uid.

Restoring only part of this (an older ledger under a newer registry, or
the reverse) is not supported: see "Limits that are accepted" in
docs/design/job-facts.md.

## Rehearsing

`--state DIR` runs every step against another state home, and leaves
launchd alone (the steps say what to start and stop by hand). With
`--cv /path/to/cv-0.37.0` as the old cv, a rehearsal makes a schema-9
ledger and real 0.37.0 jobs, backs up, migrates, and runs the drill
against a cv-jobfacts started by hand with `-state DIR`. That was done on
2026-12-27 with cv 0.37.0 and this tree: three 0.37.0 jobs (passed, failed,
cancelled) read the same after the migration, 0.37.0 refused the migrated
ledger, and the drill went from `done`, attempt 1, to `failed`, attempt 2.
The ordinary private rehearsal does not exercise launchd. A separate
run with a private cvd under a temporary launchd label verified the
shutdown check. Read what `stop` and `publish` print without `--apply`
before running them with it.
