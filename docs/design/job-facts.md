# Job facts: cv's job state as rows

A program that waits for a cv job to end has had three ways to learn of it:
block on `cv -wait`, poll `cv -status`, or register a webhook or T3 notice
for that one job when it is submitted. Each needs the waiter and the job to
agree in advance, or to be up at the same moment.

`cv-jobfacts` (the `jobfacts/` module) is a fourth: cv says where every job
stands, as rows in a table, and serves the table as a
[sqlpipe](https://github.com/marcelocantos/sqlpipe) master. A waiter keeps a
replica **scoped to the jobs it cares about** and subscribes to its own
copy. It is brought level whenever it connects, so a job that ended while
the waiter, or cv-jobfacts, was down is learnt of when they next meet.

The worst thing this can do is tell a waiter a job ended when it did not,
or how another job or another launch ended. The design below is built
around never doing that: an ending is always the ending of one launch of
one job, named as (`uid`, `attempt`) from cv's ledger to the reader, and
anything short of proof of that is said as not knowing.

## The rule

**The table is what cv last said, and nothing else.** There are no events,
no order of arrival, no memory of which jobs have been "handled".

- cv says where every job stands (`cv -watch-jobs`, below): the whole set,
  derived each time from the registry and the ledger as they are now.
- cv-jobfacts makes its table agree with that (`table` in
  `jobfacts/publisher.go`, a function of the latest sighting and the rows
  held, and of nothing else).
- A replica converges on the table.

So a job that was resumed, a job that turned up late or under a lower id,
300 jobs that arrived while cv-jobfacts was down, a record cv removed and a
write that failed are all the same case: the table differs from what cv
says, and the next pass makes it agree. No case has code of its own.

The first version followed each job by its events (a directory appearing, a
`cv -wait` returning) above a high-water mark of ids. Every fault found in
its review was an event it missed or an id it had passed.

## The tables

    CREATE TABLE job (
      id INTEGER PRIMARY KEY,   -- cv's job id
      uid TEXT NOT NULL,        -- names this job and no other, for good
      attempt INTEGER NOT NULL, -- launches so far: 2 after a resume
      state TEXT NOT NULL,      -- running, done, failed, cancelled, interrupted; or unknown
      exit_code INTEGER NOT NULL DEFAULT 0,
      label TEXT NOT NULL DEFAULT '',
      created INTEGER NOT NULL DEFAULT 0,   -- ms since 1970, 0 when not known
      finished INTEGER NOT NULL DEFAULT 0
    );
    CREATE TABLE feed (
      id INTEGER PRIMARY KEY,   -- always 1
      state TEXT NOT NULL,      -- level, or behind
      detail TEXT NOT NULL DEFAULT '',  -- why it is behind
      level INTEGER NOT NULL DEFAULT 0  -- ms: job was level with cv at this time
    );

They are in `jobfacts.db`, beside `ledger.db`. `job` holds no command,
directory, environment, metadata or log path: a scope filters rows and not
columns, so what must not leave cv is not in the table at all.

**`uid`** is written by cv's ledger when it reserves the job's id (below),
and repeated in the job's record. cv does not reuse an id, but a registry
that was wiped starts again from 1, and the uid tells that job 7 from this
one. A job from before ids were reserved has its id and creation time
(`cv.JobUID`).

**`attempt`** is the ledger's count of the job's launches. An ending is the
ending of that launch.

**The states** are cv's: `running`; the endings `done`, `failed` and
`cancelled`; and three ways of not having ended. `interrupted` is a launch
that stopped without a result. `unstarted` is a job with a record and no
launch. `unreadable` is a job whose record or result is there and cannot be
believed; it is the one state with an empty uid, because what is in the
directory may not be the job the ledger gave the id to.

**`unknown`** is cv-jobfacts's word, not cv's: cv no longer has the job, and
how its latest launch ended is not known. It is not a verdict.

**Retention.** A job cv still has that has not ended always has its row. Of
the rest, the newest `-keep` (5,000) do. Rows are dropped from the table and
from memory together: memory is the table.

## Whose ending

Every false verdict found in review was an ending accepted without proof
that it belonged to the job and the launch being asked about, and was
current. So each step carries the proof, and checks it.

**In cv (`jobStandingIn`, `job.go`).** A job's state is in two places, the
ledger and its directory, and nothing reads both at once. The rule asks the
ledger which launch is the latest, reads the files, and asks again; if the
job was launched in between it reads everything again. A result names
whose ending it is: the job (`uid`) and the launch that wrote it (`attempt`,
`lease_id`), and so does the cancelled marker. One counts only as the latest
launch's: it names that launch, and the record shows that the latest launch
got as far as clearing the previous one's files. So a result left by attempt
1 is never "attempt 2, failed".

Attempt and lease numbers are small numbers that every ledger gives out
again; only the uid makes the three one launch of one job. A job's process
is told its directory by path, and a process that outlived a registry and
ledger that were moved aside once wrote its "passed" into the directory of
the new registry's job 1, attempt 1, lease 1. Two things now stop that
(`whoseEnding`, `launchOwnsDir`):

- **Reading.** For a job whose id the ledger reserved, a result or marker
  is an ending only if it names the ledger's uid for the id, an attempt and
  a lease, and those are the latest launch's. One that names nothing
  (`{}`, `null`, an empty file, an exit code and a time alone), another
  job, or a launch the ledger does not have is `unreadable`: it is there,
  and it is no proof of anything. The same goes for a record whose uid is
  not the ledger's. The status commands apply the same rule as the watch.
- **Writing.** A job's process writes how it ended only into a directory
  whose record names its own launch token. Into another job's directory, or
  one where its job has been launched again, it writes nothing and says so
  in its own log.

**Jobs from before ids were reserved.** The older rule, under which a result
is an exit code and a time and a marker is an empty file, applies only to a
job that provably predates reservations: the ledger has no reservation for
its id, and its record has no uid. cv gives such a job no uid when it is
resumed, so anything in its directory that names one is not its own.

What cannot be read is not guessed at. A result that is cut short, or `{}`,
is `unreadable`, not `interrupted` (cvd resumes interrupted jobs) and not
`done`. A ledger that cannot be asked whether a worker is alive is an
error, not a dead worker. The status commands show `unstarted` and
`unreadable` as interrupted, with a note, and do not resume the second with
the interrupted jobs.

**In the watch.** A job is the ledger's job only if its record carries the
uid the ledger reserved its id with. The watch holds the ledger file and the
registry directory open, and compares what is at their paths with what it
has open at every look: a ledger or registry that was replaced is another,
and everything remembered is forgotten. It remembers endings only, each
with the directory it was read from.

**In cv-jobfacts (`table`).** An ending held for a job cv no longer has is
kept only with proof that it was the last launch. The watch says, with the
jobs, the newest 5,000 jobs the ledger knows and the registry does not
(`gone`: id, uid, launches); the ledger never forgets a launch. A held
ending stands if the ledger still knows the id as that uid's and has no
later launch. Otherwise the row is `unknown`, with the later attempt when
the ledger shows one. A job that failed, was resumed and passed while
cv-jobfacts was down, and was then cleaned, is "unknown, attempt 2", never
"failed, attempt 1". "Still knows the id as that uid's" means the ledger
reserved the id with that uid: a job from before ids were reserved has no
uid in the ledger, so nothing proves that the launches the ledger counts
under its id are that job's, and once its record is gone its row is
`unknown`.

**In the reader.** See the rule below: the uid it first saw, kept where it
survives a restart; the highest attempt it has seen; the feed's level,
checked when it answers; and a row that has gone, which takes back what it
said.

## The reader's rule

A row is a verdict only when all of this holds; anything else is "not known
yet", never "ended":

1. the replica is connected and live. Its connection, not its state: a
   sqlpipe replica's state stays Live after the connection is lost;
2. `feed.state` is `level`;
3. `feed.level` is no older than the moment the reader started asking, and
   no older than about 45 seconds;
4. the row's state is `done`, `failed` or `cancelled`;
5. the row's `uid` is not empty and is the one the reader first saw for the
   id, which it keeps across its own restarts;
6. the row's `attempt` is no lower than any the reader has seen. An ending
   it reported for a lower attempt is out of date once a higher one shows,
   whether or not it saw that one running.

And one more, which is about what the reader has already said:

7. when 1 to 3 hold and the job has no row (or the row is another uid's,
   or `unknown`), an ending the reader reported for it is withdrawn: it
   shows a problem, not the old words. When 1 to 3 do not hold it has been
   told nothing, and may go on showing what was last known.

Rule 7 is there because rows are dropped (`-keep`). Job 1 passes and is
published. With cv-jobfacts down it is resumed and fails, and a newer job
ends; under `-keep 1` the first table cv-jobfacts writes when it is back
has no row for job 1, and "failed, attempt 2" is never said. Nothing
cv-jobfacts could publish tells a reader which dropped rows had changed
first, so the reader takes the absence itself as the news.

The rule is applied when the reader answers, not when it stores a row: a
stored ending answers a later question only if 1 to 3 hold again then.

Rule 3 is what makes a stale row harmless. cv-jobfacts's database outlives
it, so when it starts, or when a job is resumed, a row can say "done" for a
moment after that stopped being true. The level is written only after the
rows are, and is never older than cv's look that the rows came from: a
reader who waits for a level newer than its own question cannot be shown a
row from before it.

cv-jobfacts writes the level when it changes from behind to level, when a
replica has connected since it was last written, and every 10 seconds while
one is connected. Not at every change to a job, so a reader scoped to one
job is sent nothing when another job changes; and not with nobody
connected, so an idle machine writes nothing. When it cannot keep up it says so: `feed.state` is
`behind` and `feed.detail` says why (cv could not be run, cv could not read
its ledger, a write failed, cv has said nothing for 15 seconds, it is
starting, it has stopped). A publisher that dies without a word leaves
`level` behind it, which is why the reader also checks the connection and
the level's age.

## How it learns: `cv -watch-jobs`

One child process, however many jobs there are. Twice a second it looks at
the registry and the ledger and derives every job's state by the rule the
status commands use (`jobStateIn` in `job.go`), then writes a line of JSON:
every job, or only the time when nothing has changed since the last line
that had them.

It **only reads**. It opens the ledger read-only (`OpenLedgerReadOnly`):
SQLite itself refuses a write, so it creates no ledger, sets no journal
mode, migrates nothing and writes no statistics. In an empty state home it
makes no file. A ledger at an older schema is an error in its line, which
the feed shows, until a cv that writes brings it up. It sends no notice,
starts no never-launched job and holds no notice back, all of which `cv
-status` and `cv -wait` do. Its ledger reads do not take the ledger's write
lock.

What a look costs when nothing is happening: a `stat` each of the registry
and the ledger, and three small ledger queries. It remembers the endings it
derived, and derives one again only when the ledger shows a new launch of
the job or the registry was listed again and the job's directory is not the
one the ending was read from. Jobs in any other state are derived at every
look. Every 10 minutes it derives everything from nothing, which bounds how
long a change neither shows (a result edited by hand) can go unseen. A
registry or ledger it cannot read fails the whole look: a job is never left
out because of an error, since a job missing from a look is a job cv no
longer has. A record that is there and damaged is a job, said as
`unreadable`.

cv-jobfacts starts the watch again when it ends, after 1 s doubling to 30 s,
and stops one that has said nothing for 2 minutes. Its child runs with no
`T3CODE_*` or `CV_JOB*` in its environment. A watch whose publisher is
killed ends at its next line, on the closed pipe.

## Job ids are not reused

cv used to give a new job the id after the highest surviving job directory.
`cv -clean-jobs` removes the directories of ended jobs, so the next job got
a used id; the ledger, which never forgets a launch, then took the new job
for already launched, and `cv -d` returned its id without starting it.

Reading "the highest id used so far" and then making the directory is not
enough either: a launcher that read it and paused, while another job came,
ran and was cleaned away, made that job's directory again. An id is now
reserved in the ledger, in one transaction, before anything is made under
it (`Ledger.ReserveJobID`, table `job_id`, ledger schema 10): the id after
every reservation, every launch and claimed submission from before
reservations, and every directory. The row is never changed or deleted, so
the id is spent whatever its launcher does next. The same row holds the
job's uid.

## Serving

`jobfacts.sock`, beside the ledger, mode 0600: a WebSocket at `/sync`
carrying sqlpipe's protocol (`transport/ws`). Every replica is served
through a `MasterView`, so the scope a replica asks for is the scope it is
sent (`Replica.SetScope`: `job` where `id IN (…)`, and all of `feed`). A
replica that asks for no scope is sent both tables whole.

Measured (`TestScopedReplicaHoldsOnlyTheJobsItAskedFor`, which logs them):
a replica scoped to one job receives about 1,250 bytes to connect and be
brought level, about 46 bytes for each change to a job outside its scope
(an empty changeset that keeps its sequence in step), and about 90 bytes
when its own job ends. While it stays connected it is also sent the level
every 10 seconds, about 90 bytes.

## Why a program of its own

sqlpipe's Go binding carries its own SQLite (it needs the session
extension), and cv's ledger driver, `mattn/go-sqlite3`, carries another.
Linked into one binary the two collide (264 duplicate symbols). Building
the ledger driver against an external SQLite (`-tags libsqlite3`) links, and
then the ledger runs on sqlpipe's SQLite; that changes how the ledger is
built for every user of cv and wants its own decision. Until then
cv-jobfacts is a separate program in a module of its own, so the `cv`
command gains no C++ dependency.

## Installing

`cv-jobfacts` and `deploy/com.marcelocantos.cv-jobfacts.plist` are in the
release archive, and the Homebrew formula installs both (the plist under
`share/cv/deploy`). The plist is a template: see its comment. Its log,
`~/.local/var/log/cv-jobfacts.log`, is rotated by nothing in this
repository.

`cv-jobfacts --help-agent` prints the guide for agents and for programs
that read the feed.

## Tests

`jobfacts/lifecycle_test.go` runs the real thing: the cv command built from
the checkout, real jobs in a registry of the test's own, the watch, the
publisher and replicas over the socket, through cleaned ids, resumes, a
backlog, restarts, a kill and the ways of not knowing.
`jobfacts/publisher_test.go` scripts what cv says, to make each fault
exactly. `jobwatch_test.go` covers the watch and the ids in cv itself, and
`jobident_test.go` holds one test for each way an ending was once given to
the wrong job or launch: a launcher paused with its id, a look that
straddles a resume, a launch that was claimed and went no further, a
registry or ledger replaced under the watch, and each kind of damaged
record. All of it is in `cv gate`.

## Limits that are accepted

These were looked at in review and left as they are. Each fails towards
"not known", except the first two, which need cv's state to be handled in a
way that is not supported.

- **Putting cv's state back by hand.** Restoring an older `ledger.db` and
  registry under the same uids makes cv count fewer launches of a job than
  it did, and cv-jobfacts publishes that. It is not supported. A reader that
  keeps the highest attempt it has seen for a uid (rule 6) is not misled;
  the Jevons service does, for as long as a card names the job.
- **Replacing the registry or the ledger while cv is in use** is not
  supported either. What is defended is the verdict: results and markers
  name the uid, a process writes none into a directory that is no longer
  its launch's, and a job from before ids were reserved that is cleaned away
  is `unknown`, since nothing ties the ledger's launches to it. A job from
  before reservations whose record is still there is matched by its id and
  creation time (`cv.JobUID`), which a replaced registry can repeat only by
  copying the record.
- **Two minutes of grace** (in the reader) for `interrupted`, `unstarted`
  and `unreadable` before a waiter is told so; and a new waiter is answered
  only by a look made after it asked.
- **`unknown` after cleaning** for a job whose latest launch nobody saw end.
- **5,000 gone ids.** The watch says which jobs the ledger knows and the
  registry does not for the newest 5,000 such ids (`jobGoneKept`). An ended
  job that was cleaned away longer ago than that becomes `unknown`.
- **`no job N` from two cleaners at once.** Two `cv -clean-jobs` (or
  `-rm`) that race can each list a job and one of them then finds it gone;
  it says `no job N` and the job is removed all the same.

## Not yet

- A job that was launched again and cleaned away while cv-jobfacts was down
  is `unknown`, though it did end somehow. Saying how would need cv to keep
  each launch's ending in its ledger, not in the job's directory.

- A job that ended more than `-keep` ended jobs ago has no row. With the
  feed level, no row for an id means cv has no unfinished job of that id; a
  reader can say so, but cannot say how such a job ended.
- A publisher's last word, `behind: stopped`, can be lost to the socket
  closing behind it. A reader does not need it (rule 1).
