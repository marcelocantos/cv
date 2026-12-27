# cv-jobfacts: guide for agents and for programs that read the feed

cv-jobfacts publishes where cv's detached jobs stand, as rows. A program
that waits for a job keeps a replica of the rows it cares about and is told
when they change. Nothing is pushed at it and it polls nothing.

    cv-jobfacts [-cv PATH] [-state DIR] [-db FILE] [-socket PATH] [-keep N]
    cv-jobfacts --version
    cv-jobfacts --help-agent

It runs as a LaunchAgent (`deploy/com.marcelocantos.cv-jobfacts.plist`) and
logs to `~/.local/var/log/cv-jobfacts.log`. It serves on `jobfacts.sock`
beside cv's `ledger.db` (`~/.local/state/cv/` unless `CV_STATE_HOME` or
`XDG_STATE_HOME` says otherwise): a WebSocket at `/sync` carrying the
sqlpipe protocol, mode 0600.

## The rows

    job(id, uid, attempt, state, exit_code, label, created, finished)
    feed(id = 1, state, detail, level)

- `job.id` is cv's job id. `job.uid` names that one job for good. cv does
  not reuse an id, but a registry that was wiped starts again from 1: the
  uid tells the two jobs apart. It is empty only for `unreadable`.
- `job.attempt` is which launch of the job the row is true of: 2 after a
  resume. **(`uid`, `attempt`) is whose ending a row is.**
- `job.state` is one of:
  - `done`, `failed`, `cancelled`: the launch `attempt` of job `uid` ended,
    and that is how. These three are the only endings.
  - `running`: it is running.
  - `interrupted`: it stopped without a result. It can be resumed, and cvd
    resumes it when it starts. Not an ending.
  - `unstarted`: it was submitted and never launched. Not an ending.
  - `unreadable`: cv has the job and cannot read its record or its result.
    The log says what. Not an ending.
  - `unknown`: cv no longer has the job, and how its latest launch ended is
    not known. Not an ending.
- `feed.level` is when `job` was last level with cv, in ms since 1970.
  `feed.state` is `level`, or `behind` with the reason in `feed.detail`.

## Reading a verdict: the rule

A row says how a job ended only when all of these hold. Anything else means
"not known yet", never "ended".

1. Your replica is connected and live.
2. `feed.state` is `level`.
3. `feed.level` is no older than the moment you started asking, and no
   older than about 45 seconds. cv-jobfacts writes the level as soon as a
   replica connects, then every 10 seconds while one is connected.
4. The row's `state` is `done`, `failed` or `cancelled`. Every other state
   means the job has not ended, or that nobody can say.
5. The row's `uid` is not empty, and is the uid of the job you are waiting
   for. Keep the uid you first saw for an id somewhere that outlives your
   process: a row with another is another job.
6. The row's `attempt` is at least the highest you have seen for that uid.
   If you told somebody how attempt 1 ended and the row now says attempt 2,
   what you told them is out of date, even if you never saw attempt 2
   running. A row with a lower `attempt` than you have seen for the uid is
   not an ending either: cv's ledger never forgets a launch, so its state
   was put back to an earlier one by hand.
7. **A row that has gone takes back what you said.** When 1 to 3 hold and
   there is no row for the id (or the row is another uid's, or says
   `unknown`), an ending you reported for that job no longer stands: stop
   showing it, and say that the job cannot be followed. Only `-keep` ended
   jobs have rows, and a job that was started again while cv-jobfacts was
   down can lose its row before its new ending is ever said. When 1 to 3 do
   not hold (the socket is gone, the feed is behind) you have been told
   nothing, and what you reported may stand as what was last known.

Apply the rule when you answer, not when you store. An ending you kept from
an earlier moment answers a later question only if 1 to 3 hold again now.

A scope must include `feed` (whole) as well as the `job` rows wanted: a
table a scope does not name has no rows in it.

Every job cv has that has not ended always has a row. Of the jobs that have
ended, the newest `-keep` (5,000) have one. So with the feed level, no row
for an id means cv has no unfinished job of that id, and nothing about how
it ended (rule 7).

A job cv no longer has (`cv -clean-jobs`) keeps the row of how it ended
only while cv's ledger shows that this was its last launch: the ledger
knows the id by the same uid, and has no later launch of it. If it was
launched again while cv-jobfacts was not looking and then cleaned away, the
row says `unknown` with the later `attempt`: the ending you were told is not
the latest, and nobody saw the latest. A job from before cv reserved ids
(ledger schema 10) has no uid in the ledger, so once it is cleaned away its
row is `unknown` too.

## What is not supported

- **Putting cv's state back by hand.** Restoring an older `ledger.db` and
  `jobs/` under the same uids makes cv count fewer launches of a job than
  it did. cv-jobfacts publishes what cv then says; rule 6 is what keeps a
  reader from taking the earlier launch's ending for the job's.
- **Replacing the registry or the ledger under running jobs.** A job's
  process that outlives its registry writes no result into the directory
  that takes its place, and a result or marker that does not name the
  ledger's uid for the job is `unreadable`. But the job's other work
  (leases, notices) went to the ledger it was started under.
- The ledger says which jobs it no longer has for the newest 5,000 such
  ids. An ended job older than that becomes `unknown`.

## When it is not working

- `feed.state` is `behind`: read `feed.detail`, then the log. The usual
  cause is that cv could not be run or could not read its ledger. It starts
  the watch again by itself, after 1 s, doubling to 30 s.
- No socket: the agent is not running. `launchctl print
  gui/$(id -u)/com.marcelocantos.cv-jobfacts` says why.
- It learns from `cv -watch-jobs`, which only reads: it opens cv's ledger
  read-only, creates and migrates nothing, sends no notice and starts no
  job. One such process runs, however many jobs there are.
- `behind` with "is at schema N and this cv reads M": the ledger has not
  been brought up to the installed cv yet. Any `cv -d`, or cvd starting,
  does it.
- `behind` with "does not say which jobs it no longer has": the `cv` it
  runs is older than this cv-jobfacts. Install them together.
- Stopping cv-jobfacts stops no job, and loses nothing: a replica is brought
  level when it is back.
