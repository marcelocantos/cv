# cv across machines

Design, 2026-12-26. Targets: 🎯T72 and its children in `bullseye.yaml`.
Built so far: the snapshot and workspace library (🎯T72.1, `snapshot.go`,
`workspace.go`). No runner, listener or network code exists. What the first
slice measured, and where it corrected this document, is in
[cross-machine-snapshot.md](cross-machine-snapshot.md) and
[cross-machine-resolution.md](cross-machine-resolution.md).

## The request

> enhance cv to be a cross-machine work orchestrator, with a runner on the
> windows machine dialing in. syncing and caching project content should be
> built in.
>
> There could be two cv runners on the windows machine: 1. a pure Windows
> runner 2. a WSL2 runner that can do Unix-style builds and tests. [...] cv
> could break a large program of work into smaller pieces: some of which can
> run on a runner on a different machine and some of which would run on a
> different machine that supports that particular subgraph or node.

## Summary

- A job stays **one job on the Mac**. Agents keep using `cv -d`, `cv -wait`,
  `cv -status`, `cv -log`, `cv -cancel` and the `cv` MCP server, and never
  talk to another machine.
- A **runner** is cv on another machine. It dials in to the Mac's cvd over
  the tailnet and holds no inbound port.
- A rule says where it can run with `[on: ...]`. A rule that says nothing
  runs on the Mac, as today. Nothing moves until a cvfile asks.
- The part of a job placed on one runner is a **leg**: an ordinary detached
  cv job on that runner, in a synced copy of the working tree, evaluated by
  the runner's own cv. The Mac's job supervisor places legs, moves files
  across the cuts between them, and reports one result.
- The runner receives the **working tree as it is on disk**, uncommitted
  edits included, addressed by content hash. It receives no git history, no
  ignored files by default and no submitting environment. The snapshot
  filters known credential paths and recognized textual private-key headers.
- Each machine keeps admitting work with its own ledger, pools and
  `[needs:]` check. The Mac only chooses where to send a leg.
- A runner is trusted with the projects its **grant** names and nothing
  else. A compromised runner can read those trees and lie about its
  results. The grant bounds the project content it receives. Any credential
  embedded in an eligible file can travel with that file.
- First slice: one goal (a Go test target) run whole on one runner. It is
  built and tested on the Mac alone, against a second cv state directory and
  a Linux container, before any other machine is involved.

## 1. What is true today

Read from the source at `fe80414` and measured on the Mac on 2026-12-26.

| Fact | Consequence |
|---|---|
| cv is Unix-only: recipes run as `sh -c`, process control uses sessions and process groups (`proc_unix.go`), the ledger is SQLite through cgo. There is no `*_windows.go`. | A WSL2 runner is the Linux cv that already ships. A native Windows runner is a port. |
| A detached job is a cv process in its own session with its own log, record and 30-second ledger lease; cvd is thin and holds no state that a restart loses (`daemon.go`). | A leg can be exactly that, on the runner. Survival of a link drop or a daemon restart is already built. |
| A job start is idempotent on a submission key (`job_submission`, final by trigger). | A leg's id is its submission key: asking a runner twice starts one job. |
| The build database (`.cv/state.json`) records SHA-256 content hashes, not timestamps. | State is meaningful on another machine; a file built elsewhere can be recorded here. |
| A job record stores the whole submitting environment (`Job.Env`; 🎯T64 found a credential in one). | Legs must not inherit that. They get no submitter environment at all. |
| An unknown annotation is a parse error (`parse.go`). | A cvfile that uses `[on:]` needs the new cv everywhere it is read, runners included. |
| Capacity comes from loadmon on `127.0.0.1:18746`, with cv's own CPU reading as fallback. | Each machine can read its own capacity. Runners without loadmon use the fallback, extended to memory and disk. |
| The tailnet holds this Mac, an iPad, a Fold and one `grokbot` node. Monkey Man and the Windows PC are not on it. | Each runner needs Tailscale installed and approved by the owner. The cvd runner port must not be open to every tailnet device. |
| The Windows PC assessment stopped: the PC holds employer material and is not company-managed (`~/work/research/2026-12-26-windows-pc/report.md`). | A runner's jobs must not be able to read the rest of their host, and employer projects must never be sent to any runner. |
| Monkey Man: M1, 16 GB, swap nearly full; Go tests of cv take 1.07 to 1.1 times the Mac's wall time; C and Swift builds fail there (`~/work/research/2026-12-21-cloud-engineering/monkey-man.md`). | A weak runner must be limited by the Mac's own record of what it can take, not by what it reports. |
| The Mac's load average during this work was 148 on 16 cores. | The point is to take test and gate work off the Mac. |

Working trees are small and git history is not. These counts leave out
submodules, which a snapshot includes: with them spyder is 45,383 files and
489 MB, and jago, the largest of the cvfile projects, 24,432 files and
904 MB:

| Repo | Files (tracked, plus untracked and not ignored) | Size | `.git` | Enumerate and stat | Hash every file, one thread |
|---|---|---|---|---|---|
| cv | 159 | 1.8 MB | 22 MB | | |
| sqlpipe | 336 | 41 MB | 152 MB | | |
| jevons | 3,531 | 91 MB | 3.5 GB | 0.40 s | 2.1 s |
| spyder | 2,287 | 87 MB | 10 GB | 0.23 s | 1.5 s |

(Timed under the load above, so these are upper bounds.) Of the 23 cvfiles
on the Mac, 6 call `git` in a recipe, always in an attest, commit, push or
release step. Those steps stay on the Mac; test steps are what moves.

## 2. Vocabulary

| Term | Meaning |
|---|---|
| Coordinator | The Mac: cvd, its ledger, and each job's supervisor process. The only place jobs are submitted. |
| Runner | cv on another machine (or another OS on the same machine), dialled in to the coordinator. Identified by a name and a key. |
| Grant | The coordinator's record of what one runner may receive: which projects, which environment variable names, what limits. |
| Snapshot | A manifest of a working tree: every file's path, mode, size and SHA-256, and a root hash over the manifest. |
| Workspace | A runner's persistent copy of one repository's tree, in which legs run and where build outputs and caches stay warm. |
| Region | A connected part of a job's graph placed on one machine. |
| Cut | An edge between regions. Files cross it. |
| Leg | One region running on one runner: a detached cv job there, in a workspace synced to the job's snapshot. |

## 3. One cv

Every command runs on the Mac and names Mac job ids. What changes is what
they show.

| Surface | Addition |
|---|---|
| `cv -status` | A placement column (`local`, `wsl`, `local+wsl`). Waiting reasons gain `wait:runner(linux)` and `sync 312/4810 files`. |
| `cv -status ID`, `cv_job`, job page | The job's legs: runner, snapshot root, bytes and seconds spent syncing, state, exit, when the runner was last heard from. |
| `cv -log`, `cv -follow` | One log. A leg's lines arrive prefixed with target and runner (`[test@wsl] ok ...`). In a local job `::step` and `::plan` lines mark the page checklist, prefixed or not. A runner job (`-on`) marks none: its log is the runner's word. |
| `cv -wait`, T3 notices, webhooks | Unchanged. The Mac job ends once; one notice. |
| `cv -cancel ID` | Stops local recipes and asks every leg to stop. |
| `cv -runners` (new) | Each enrolled runner: connected or not, what it offers, free capacity and the reading's age, legs, workspace disk use, grant summary, measured link rate. The counterpart of `cv -pools`. |
| `cv_runners` (new, MCP, read-only) | The same. |
| `cv_jobs` with `attention` | Also lists a job whose runner was lost and a node no machine can run. |

A foreground `cv test` places legs the same way, through cvd. With no cvd,
a rule that could run locally does, and a rule that could not fails saying
remote placement needs cvd.

Runners are not coordinators. A cv on Monkey Man still runs local jobs as
it always did; it cannot submit work to the Mac or to another runner.

## 4. Saying where a rule can run

### `[on: ...]`

```text
!test [on: any] [needs: cpu=4 mem=4G]: build
    $go test ./...

!test-linux [on: linux]:
    $go test ./...

build/win/app.exe [on: windows]: $src
    $go build -o $target ./cmd/app

!train [on: cuda] [needs: gpu=1 vram=10G]:
    python train.py

!gate: test test-linux
    ./scripts/attest.sh
```

The value is a list of terms that must all hold on the machine that runs the
recipe:

| Term | Holds on |
|---|---|
| (no annotation), `local` | The coordinator only. Today's behaviour, and the default. |
| `any` | Any machine the grants allow, the coordinator included. |
| `linux`, `darwin`, `windows`; `arm64`, `amd64` | A machine of that OS or architecture. |
| `go>=1.25`, `zig`, `java>=21` | A machine whose probe for that tool reports a version that satisfies it. |
| `cuda`, `wsl`, any other word | A machine carrying that label. |
| `@monkey-man` | That runner by name. For trials, not for committed cvfiles. |

`[on:]` is a statement by the project that the rule does not depend on
things only the Mac has: the Mac's toolchains, global caches, local
services, devices, signing keys, git state. Only the project knows that,
so placement is opt-in, rule by rule. `cv -on SPEC goal` applies SPEC to
the goals and to rules beneath them that have no `[on:]`, to try a rule
remotely before editing the cvfile, and to ad-hoc commands
(`cv -d -on linux -- uname -a`).

`[on:]` is not part of a rule's identity, as `[pool:]` is not: changing it
makes nothing stale.

### What a runner offers

A runner publishes facts about itself. They are used to match `[on:]`, never
to decide what it may receive (section 7).

| Fact | Source |
|---|---|
| OS, architecture, environment (`native`, `wsl`) | The cv binary. |
| Cores, memory, GPUs (model, memory) | The OS; `nvidia-smi` where present. |
| Tools and versions | Probe commands in the runner's `runner.yaml`. Defaults probe `go`, `rustc`, `zig`, `java`, `cc`, `python3`, `docker`. |
| Labels | `runner.yaml`. `cuda` and `wsl` are set by detection. |
| Pools | The runner's own `pools.yaml`. A runner offers only pools that file lists. |
| Free capacity | loadmon where it runs; otherwise cv's own host reading. A reading older than 30 seconds is no reading, as on the Mac. |

### Pools and needs

A pool is a resource of the machine a recipe runs on, so a remote recipe
holds its pool slot on the runner and none on the Mac. Moving a
`[pool: default]` rule to a runner frees a `default` slot on the Mac.

A runner offers a pool only if its `pools.yaml` names it. On the Mac an
unlisted pool keeps its implicit size of 1. So `[pool: lab]`, `[pool: ops]`
and any pool that stands for something attached to the Mac keep their rules
on the Mac with no further declaration.

`[needs:]` is checked on the machine that runs the recipe, by that
machine's own ledger, exactly as today. It gains `gpu=N` and `vram=SIZE`
(🎯T72.13). A need larger than every eligible machine is rejected when the
job is planned.

A pool that spans machines (one licence seat shared by two runners) is out
of scope. It would live in the coordinator's ledger under a distinct
syntax.

## 5. Splitting a graph

### Regions

The coordinator evaluates the cvfile, as it does today, and labels each node
with the machines that may run it: those that satisfy its `[on:]`, offer its
pool, and hold a grant for the project. It then places each node and groups
connected nodes with the same placement into regions.

A local region runs as today. A remote region becomes a leg. For a region
rooted at node N on runner R:

1. Find F, the nodes in N's closure that are not placed on R.
2. Build each node in F wherever it is placed (recursively, in parallel).
3. Bring R's workspace to the job's snapshot, and put the outputs of F
   that the region reads into it.
4. Ask R to run `cv N` in that workspace, with F declared as provided:
   R's cv treats those targets as files that exist, not as rules to run.
5. When the leg ends, collect what crosses back (section 6).

So the unit sent to a runner is a subgraph, not a single recipe. A graph of
a thousand object files placed on one runner is one leg, built by that
runner's cv with its own `-j`, pools and capacity check, and its own
`.cv/state.json`, so an unchanged node is not rebuilt there.

```mermaid
flowchart BT
  gen["gen/schema.go<br/>(local: needs a Mac tool)"]
  build["build (on: any)"]
  test["test (on: any)"]
  wintest["test-windows (on: windows)"]
  winexe["build/win/app.exe (on: windows)"]
  gate["gate (local: git, attest)"]
  gen --> build --> test --> gate
  gen --> winexe --> wintest --> gate
  subgraph LEG1["leg on wsl"]
    build
    test
  end
  subgraph LEG2["leg on windows"]
    winexe
    wintest
  end
```

Here `gen` runs on the Mac first; its output crosses two cuts; two legs run
at once; `gate` runs on the Mac when both report.

### Nodes that are always cuts

These never sit inside a leg. The coordinator runs them one at a time
itself, so their record lives in the Mac's `.cv/state.json` whatever machine
ran the recipe:

| Node | Why |
|---|---|
| A rule with `[gate:]` | Only the owner answers a gate, on the Mac. The gate is passed on the Mac before the recipe is placed. |
| A `[once]` task | Whether it has run must not depend on which machine's state is asked. |
| A rule with `[provenance: local]` (section 7) | The coordinator checks its inputs' provenance. |

### The runner evaluates the cvfile itself

The coordinator sends target names, not expanded recipes. The runner's cv
reads the cvfile in its workspace and expands variables, `$[shell ...]`,
conditionals and tool paths for its own machine. A recipe expanded on the
Mac would carry `/opt/homebrew/bin/clang` to Linux.

The cost is that two machines may not see the same graph: an OS conditional
can add a node on Linux that the Mac never saw. The rule:

- The coordinator's graph decides the partition.
- A leg that meets a node it may not run and was not given (a `[gate:]`, a
  `[once]`, an `[on:]` it does not satisfy) stops and reports that node as
  **needed**. It does not fail.
- The coordinator builds the needed node where it can run, ships its
  output, and runs the leg again. The runner's build database skips what
  already finished.
- A needed node that no machine can run fails the job, naming the node and
  the machine that discovered it.

The same loop serves a `[scan:]` rule that discovers an in-graph dependency
on the runner. In the prototype, missing tools and repository metadata
caused evaluation failures and dropped edges. The comparison now reports
incomplete graphs separately from complete agreement
([cross-machine-resolution.md](cross-machine-resolution.md)).

- The runner reports the leg's graph before it runs anything. The
  coordinator compares the nodes, normal prerequisites, order-only
  prerequisites and configuration requirements in both directions.
  A missing or additional node or edge makes placement fail by name.
- Compare required evaluation diagnostics as well. A failed
  `$[shell ...]` still expands to an empty string. Use
  `$[shell? command -v ccache]` for a probe whose failure is expected,
  or `$[optional ...]` around an intentionally optional expansion.
- `[needs:]` must be checked against the machine when a rule is about to
  run there, not when the cvfile is read. Today one rule with
  `[needs: mem=16G]` makes jago's whole cvfile unreadable on a machine with
  15.7 GB, goals that need nothing included.

### Staleness across machines

- A remote node's staleness is the runner's to decide, from the runner's
  state.
- The coordinator skips a leg without contacting the runner only when the
  snapshot root, the goals, the variables and the provided files' hashes
  all equal those of that node's last successful leg, and its outputs on
  the Mac still hash the same. A root hash that matches means no file in
  the tree changed.
- A file built remotely and brought home is recorded in the Mac's state
  with its input hashes, its output hash and where it was built. A later
  local edit changes an input hash, so the Mac sees it stale without
  asking anyone.
- Placement prefers the runner that last built the node, because its
  workspace is warm.

## 6. Content: sync, artefacts, caches

### What is on disk, when the disk is elsewhere

Locally, a job runs in the directory it was started from and sees the files
as they are when each recipe runs. Remotely there has to be a moment:

> A job's remote work sees one tree: the working tree as it was when the
> job's first leg was dispatched. Uncommitted edits and untracked files
> that git does not ignore are included. Later edits are not seen by that
> job.

Local nodes of the same job still read the live directory. A file built
remotely from the snapshot and brought home is recorded with the snapshot's
input hashes, so if the sources moved on meanwhile the next run rebuilds
it. Content hashing makes the mixture safe, not just tolerable.

A job that never places a leg takes no snapshot and costs nothing new.

### The snapshot

| Part | Rule |
|---|---|
| File set, git directory | Tracked files (intent-to-add included), and the untracked files that the goal's declared inputs match, spelled as they are on disk. Declared inputs are the prerequisites no rule makes and the `[reads:]` globs in the goal's graph, with the cvfile and its includes. Any other untracked file that git does not ignore fails the dispatch by name. Git's index identifies submodules, which are listed in the same way. |
| File set, no git | The declared inputs only. A tree that declares none is refused. Nested repositories are withheld. |
| Adjustments | `sync` statements in the cvfile add ignored paths the build needs (a vendored SDK) and drop paths it does not (raw assets). |
| Withheld by the snapshot | `.git`, `.cv`, known credential names and paths, and private-key files known by their content (they start with a header line, or are a PEM bundle or JSON document holding one). OpenSSH filenames are matched exactly: `id_rsa`, `id_dsa`, `id_ecdsa`, `id_ed25519`, `id_ecdsa_sk` and `id_ed25519_sk`. The broader policy includes cloud, registry and cluster configuration, keychains, tokens and environment files. |
| Not carried, and reported | A git repository inside the tree that is not a submodule, a submodule that is not checked out, sockets and pipes. Empty directories are not carried, as in git. |
| Entry | Path relative to the root with `/` separators, type (file, symlink), executable bit, size, SHA-256. Symlinks are recorded, not followed. |
| Root | SHA-256 of the sorted manifest. The job records it; `cv -status ID` shows it. |
| Consistency | Files are stat-ed again after hashing. One that changed during the pass is hashed again. Each directory is opened from its parent's handle and must still be that directory, so a link swapped into the tree fails the snapshot. Each blob is checked against the manifest, and for a private key, before any byte of it is sent. |
| Git facts | The leg's recipes see `CV_SNAPSHOT`, `CV_GIT_COMMIT` and `CV_GIT_DIRTY`. There is no repository on the runner. |
| Report | The job log names each withheld file that the goal's inputs name, with the reason (credential name, key header, ignored by git), and counts the rest. |

Hashes and private-key classifications are remembered between jobs in a
file, keyed by device, inode, change time, mtime and size. cv's own
`(path, mtime, size)` cache would not do: it lives in one process, and it
misses an edit that restores size and mtime.

**No git history on the runner.** The trees are megabytes and the
repositories are gigabytes; history is where purged secrets live; and
recipes that need git (attest, push, release) are the ones that must stay
on the Mac anyway. A cvfile whose test step shares a recipe with its attest
step (cv's own `!gate` does) splits the test into its own rule to make it
portable. A repository view on the runner is a later option
(🎯T72.15), built on git's own fetch if a real rule needs it.

### Transfer

The coordinator keeps, for each runner workspace, the manifest it last
sent. The difference from the new snapshot is computed on the Mac with no
round trip, which gives the placement step an estimate of the bytes a sync
would cost. It is only an estimate: a leg can rewrite a source file (a
formatter, a generator), so the runner compares the snapshot with the files
in its workspace, not with the last manifest, and asks for what differs.

- The runner asks for the blobs it lacks by hash. The coordinator streams
  them in one compressed response, small files packed together. The runner
  verifies each hash before it writes.
- A runner may fetch a hash only if it appears in a manifest of one of its
  own live legs. It cannot probe the Mac for another project's content.
- Every connection is opened by the runner. Content to the runner is the
  response to its request; outputs from the runner are its uploads.
- A sync is resumable: blobs already written are not asked for again.

What the link has to bear:

| Case | Bytes moved |
|---|---|
| First leg of a repository on a runner | The whole working set, submodules included: 2 MB (cv) to 904 MB (jago). Writing it costs about 0.6 to 0.8 ms of CPU a file whatever the link. |
| A later leg, same or sibling worktree | Changed files only. Typically kilobytes. |
| Unchanged tree | The root hash. |
| Outputs coming home | Only files a local node or the job's goal needs, fetched when needed. |

The coordinator measures each runner's rate from real transfers and shows
it in `cv -runners`. Placement counts estimated sync time, so a runner
reached through a slow relay gets less work without anyone configuring it.

### Workspaces

A runner keeps a small number of **slots** per repository (default 2). A
repository is identified by its origin URL, or its path where there is
none, so every worktree of one repository shares the same slots, and a new
worktree's first leg moves only what differs.

- A leg holds a slot for its whole run. A second leg for the same
  repository takes another slot or waits.
- The slot's path is stable (`<root>/ws/<repo>/<n>`), so tools that key
  caches by absolute path stay warm.
- Syncing a slot writes new and changed files, and removes files that the
  previous snapshot had and this one does not. It refuses collisions with
  unowned files and links before fetching. Build outputs are the slot's
  warm cache.
- Unchanged files keep their mtimes.
- Installation replaces file inodes when content or executable bits change.
  A journal distinguishes prepared files from installed files after an
  interruption. Its record and the workspace have stable directory identities.
- The slot chosen is the free one whose manifest is nearest the new
  snapshot. A new slot is seeded by copying from a sibling slot before
  anything is fetched.
- There is no separate blob store. A slot's files are located by path and
  known by hash from its manifest, checked by the same stat cache.

### Files across cuts

- A node's outputs are its declared targets and its `[writes: manifest]`
  paths. A task that leaves files behind without declaring them has nothing
  to send; a rule whose output another machine needs must be a file rule.
  That pressure is deliberate.
- The runner reports each output's path, hash, size and build record. The
  coordinator fetches a file only when a local node or the job's goal
  needs it, writes it beside its destination and renames it into place,
  and records it in the Mac's build database with where it came from.
- A file going from one runner to another passes through the Mac. Direct
  transfer between runners is an optimisation for later.
- The coordinator accepts an output only at a path that is a declared
  target or declared dynamic output of a node that leg ran, under the
  project root, not inside `.git` or `.cv`, and not a path the snapshot
  holds. A runner cannot write a source file, a hook or a cvfile on the
  Mac.

### Caches and disk

| Where | What | Bound |
|---|---|---|
| Runner, per slot | Build outputs and `.cv/` state | Slots are evicted least recently used when the runner is over budget. A slot in use is never evicted. |
| Runner, shared | The runner user's own tool caches (Go module and build cache, Cargo, Gradle), as on any machine | Inside the runner's root, so the same budget covers them. |
| Runner | `disk_budget` in `runner.yaml` covers everything under the runner's root. Over budget with nothing evictable, the runner takes no new leg and `cv -runners` says `no disk`. | Set per machine; no default above 50 GB. |
| Mac, first slices | Nothing. Blobs are read from the working tree when the runner asks, during dispatch. A file edited between the snapshot and the fetch no longer matches its hash: the sync fails, having changed nothing, and dispatch takes a new snapshot. | Zero bytes. |
| Mac, split graphs | A job with legs on two runners must hold its snapshot until the second leg starts. Changed files are pinned with APFS `clonefile` on the tree's own volume, which costs no space until the file changes. | Capped (10 GB, 7 days), least recently used. |

A dependency fetched from a private source cannot be fetched on a runner,
which holds no credentials. Such a project vendors it, or keeps that rule
local.

There is no cross-machine build cache keyed by action. cv's rules are not
hermetic, so a key that claimed "same inputs, same output" would be a
guess. Reuse comes from each workspace's own build database.

## 7. Identity, dial-in and trust

Running a leg is remote command execution, in both directions that matter:
the Mac makes the runner run commands, and the runner returns results and
files that the Mac then acts on.

### Dial-in

- cvd gains a third listener, loopback only, for runners (18752 is free
  today). It serves nothing else: not MCP, not job pages, and not
  `/gates/<id>/answer`. Tailscale Serve publishes it to the tailnet, never
  Funnel, as Galley is published.
- A runner makes ordinary HTTPS requests to that address and holds one
  long poll open for changes. No port is opened on any runner, and nothing
  on the Mac connects outward to one.
- The listener has five operations: open a session, exchange state rows
  (section 8), append to a leg's log, fetch blobs, upload outputs.
- The tailnet ACL allows only devices tagged as cv runners to reach that
  port, and gives those devices no other access. Without this the
  `grokbot` node could reach it. This is the owner's setting in the
  Tailscale console.

### Enrolment

1. On the Mac, `cv -runner-enrol NAME` creates a pending enrolment and
   shows a one-time code on the gate page. It is a human gate: only the
   owner answers it, and agents must not.
2. On the runner, `cv -runner-join URL` asks for the code, generates an
   Ed25519 key that never leaves that machine, and registers the public
   key. It pins the coordinator's public key in return.
3. The owner approves on the Mac. The runner now exists, with an empty
   grant: it can connect and receives nothing.

Every runner request is authenticated by that key (a signed challenge
yields a short-lived session token). The runner checks the coordinator's
pinned key on connect, since it will run whatever that address tells it to.
`cv -runner-disable NAME` stops new legs, asks for its legs to stop and
refuses its results at once; `-runner-revoke` removes the key.

### Grants

`~/.config/cv/runners.yaml` on the Mac:

```yaml
never:                      # checked first; no grant can override it
  - github.com/*/hms*
  - github.com/<employer-org>/*
runners:
  monkey-man:
    projects: [github.com/marcelocantos/cv, github.com/marcelocantos/sqlpipe]
    env: []                 # environment variable names it may be sent
    release: []             # withheld file patterns it may be sent
    limits: {legs: 3, mem: 4G}
  wsl:
    projects: [github.com/marcelocantos/*]
    limits: {legs: 6}
```

- A project is named by its origin URL, or a path pattern where it has
  none. A project no grant names goes nowhere. The default is deny.
- `never` lists what no runner may receive, whatever a grant says, so a
  broad pattern cannot sweep in an employer repository.
- `limits` are the Mac's own record of what a machine can take, such as
  the measured limits in the Monkey Man note. They hold whatever the
  runner reports about itself.
- A change to this file takes effect when the owner approves it at a gate.
  cvd keeps the approved grants in its ledger and uses those.

Two keys must turn before a rule runs elsewhere: the project marks the rule
`[on:]`, and the owner grants that project to that runner.

### What leaves the Mac

| Thing | Leaves? |
|---|---|
| Files in the snapshot of a granted project | Yes. |
| Ignored files, `.git`, withheld names | No, unless the grant releases a name. |
| Untracked files no input declares | No. The dispatch fails and names them. |
| The submitting environment | No. A leg runs in the runner's own environment, plus cvfile variables (the cvfile is in the tree) and `name=value` arguments given to cv. Environment variable names in the grant's `env` list are the only others. |
| Webhook tokens, T3 thread ids, the job's `-about` text | No. Notices are sent by the Mac. |
| Credentials in project files | The first guard is the file set: untracked files go only if declared, and ignored files never. The name and private-key-header rules apply on top, to tracked and declared files. A secret under another name that is tracked or declared is sent. Only grant a runner project trees it is trusted to read. |

### What a compromised runner can do

| It can | Contained by |
|---|---|
| Read the trees it was sent | Grants and `never`; no history; no ignored or withheld files. |
| Report that failing tests passed | Not preventable. Every result is recorded with the runner that produced it (job record, build database, attestation text), so everything a runner touched can be listed after the fact. `[provenance: local]` excludes it where that matters. |
| Return a poisoned file | Outputs land only at declared output paths, never over a source file, hook or cvfile. A local recipe that runs a returned binary trusts the runner as much as it trusts the code. `[provenance: local]` on a rule refuses inputs built anywhere but the Mac, through any number of steps. |
| Flood logs or uploads | Per-leg and per-runner quotas; a leg over quota is stopped and marked. |
| Attack cvd | It reaches one listener with five operations, each checked against its own legs. It cannot answer a gate, start a job, or read another runner's rows. |
| Reach other machines | The tailnet ACL gives it one port on one host. |

`[provenance: local]` is the opt-in strict mode. A rule that signs,
uploads or attests for a release can require that everything it consumed,
directly or through other nodes, was built on the Mac; cv then rebuilds
locally or refuses.

### What a compromised Mac can do to a runner

Run anything as the runner's user. So on every runner:

- cv runs as a **dedicated unprivileged user** with no sudo, whose home is
  the runner's root. It cannot read the machine owner's files given
  ordinary permissions. On a Mac this is a LaunchDaemon with `UserName`;
  on Linux a system unit with `User=` and `ProtectHome`.
- On WSL2, a **separate distro** used for nothing else, with Windows drive
  mounting and Windows interop turned off, running as a non-root user. The
  leg then cannot see `C:\`.
- Recipes run with the runner's root as the only writable place where the
  platform makes that cheap (`sandbox-exec` on macOS, a systemd sandbox or
  bubblewrap on Linux). This is a later hardening, not the first slice.

This also makes a runner a safer place than the Mac for a test suite that
might delete what it should not: the worst case is the runner's own root.

## 8. State shared between cvd and a runner

The two sides share state, not messages. Each fact has one writer and a
stable key, and each side acts on what it sees.

| Table | Writer | Key | Holds |
|---|---|---|---|
| `leg` | Coordinator | leg id | Runner, repository, snapshot root, goals, variables, provided files, priority, attempt, and what the coordinator wants: `run`, `stop` or `forget`. |
| `runner_fact` | Runner | runner | OS, architecture, cores, memory, GPUs, tools, labels, pools, cv and protocol version. |
| `runner_reading` | Runner | runner | Free CPU, memory, disk, GPU memory; the runner's own sample time. |
| `slot` | Runner | runner, repository, slot | Manifest root, bytes, last use. |
| `leg_status` | Runner | leg id, attempt | Phase (`syncing`, `waiting`, `running`, `done`, `failed`, `stopped`, `interrupted`, `needed`), exit status, cause, times, log length, output manifest, needed nodes. |

- A runner sees a `leg` that wants `run` and has no job: it starts one,
  with the leg id as the submission key. It sees `stop`: it stops the job.
  It sees `forget`: it deletes the job's record.
- The coordinator sees `leg_status` reach `done`: it collects outputs and
  goes on.
- A runner that was away for an hour reads the rows and does what they now
  say. Nothing was queued for it, so nothing was lost, and nothing needs an
  acknowledgement or a retry.
- A runner sees only its own rows.
- Grants, link measurements and when each runner was last heard from are
  the Mac's alone and are not shared.

The log is the one ordered stream: bytes of a leg's output, addressed by
offset. The runner sends from the offset the coordinator holds; a repeat is
harmless. Blobs and logs are files and move as files.

This is the shape sqlpipe replicates (single-writer tables, stable keys,
convergence as delivery). Whether cv links sqlpipe for it is decision D3.
The first slices exchange the same tables over plain HTTPS: each side sends
its own rows when they change and the other replaces its copy, which
converges by itself. Moving to sqlpipe later replaces that exchange and
leaves the schema alone.

## 9. Failure, cancellation, retries

### Time

There is no shared clock. Each side times the other by its own uptime
clock, which stops while the machine sleeps, as lease expiry does today. A
Mac that slept for an hour has not seen its runners be silent for an hour.

### Cases

| Event | What happens | What cv shows |
|---|---|---|
| Link drops, runner alive | The leg carries on; it is a detached job there. On reconnect the log catches up by offset. | `running on wsl (unreachable 2m)` |
| Mac sleeps or cvd restarts | The same. Legs keep running while the Mac is shut. | On wake, the true state. |
| Runner's cv daemon restarts | Legs are detached and survive, as jobs survive a cvd restart. | Nothing. |
| Runner reboots or powers off | The leg is interrupted. When the runner returns it reads the `leg` row: if still wanted, it resumes (finished rules are skipped by its build database). | `interrupted on wsl; resumes when it returns` |
| Runner silent past `runner_lost_after` (10 min) | The leg is marked lost. If another machine can run the region and it holds no `[once]` work of unknown outcome, the coordinator places a new attempt elsewhere. Otherwise the job needs attention. | `runner lost`, in `cv_jobs` attention |
| The lost runner comes back | Its old attempt's row says `stop`; it stops it. Results from an old attempt are refused. | |
| Recipe fails on the runner | The job fails with the leg's exit status. No retry: a failed test is a result. | `failed (exit 1 on wsl)` |
| Sync fails, or no workspace disk | Retried on the next eligible machine; if none, the node fails as an infrastructure fault. | `failed: sync`, distinct from a work failure |
| No machine can ever run the node | Fails when the job is planned. | `no enrolled runner offers windows` |
| A machine could, but is offline or full | The node waits, saying which runner it waits for, up to `[on-timeout:]` (decision D2), then fails. It is never skipped. | `wait:runner(windows): win is offline` |
| `cv -cancel` | Local recipes stop; every leg is asked to stop. A leg on an unreachable runner is stopped when it reconnects. | `cancelled (leg on wsl not yet confirmed stopped)` until it is |
| Coordinator gone for 24 h | The runner stops the leg and frees its slot. | |

Every failure carries a cause, one of `work`, `runner-lost`, `sync`,
`placement` or `cancelled`, so infrastructure faults are counted apart from
failing tests.

**Exactly once does not survive a lost machine.** If a runner vanishes
while running a `[once]` task, nobody knows whether it ran. cv does not
guess: the job needs attention, and the owner or the agent that started it
decides whether to wait for the runner or run the task again elsewhere.

### Floors and nudges

Sync time and time waiting for a runner are reported separately on the job
and excluded from the waste ratio, as pool queue time is. A baseline entry
already names the kind of machine it was measured on; a leg is compared
with the entry for its runner's kind, and with none it is not judged for
drift. A recipe timeout stays wall clock on the machine that runs it.

## 10. Scheduling across machines

Two levels, and only the lower one is authoritative.

1. **Placement**, on the Mac. For a region, the candidates are the Mac and
   the connected runners that satisfy `[on:]`, the pool, the grant and its
   limits, and whose total capacity could ever meet `[needs:]`. A runner
   with no fresh reading is not a candidate.
2. **Admission**, on the chosen machine, by its own ledger, pools,
   `sys:capacity` queue and priority, unchanged.

First policy, deliberately simple:

- If the Mac's reading fits the region now, run it locally.
- Otherwise send it to the candidate with the most headroom after
  counting legs already dispatched there but not yet running (the
  three-minute claim cv already uses), preferring a runner with a warm
  slot and discounting by estimated sync time.
- If nothing fits now, queue on the best candidate. A leg still waiting
  after a few minutes is moved if another machine fits; it has not
  started, so moving it is safe.

That takes work off the Mac only when the Mac is busy, which today is
always. A weak runner gets little because its limits and readings admit
little; an absent one gets nothing; and a job whose rules say `any` still
runs when no runner exists. Later the policy can use measured times per
machine kind from the baseline, and a setting to send filler work away
first.

`-priority` travels with the leg and is honoured by the runner's queues.
The coordinator's `-j` counts local recipes only.

## 11. The Windows machine

Two runners, each its own enrolment, key and grant.

**`wsl`: Linux in WSL2.** The cv that already ships for Linux. It offers
`linux`, `amd64`, `wsl`, and `cuda` if the GPU is passed through. It gives
the Mac something it lacks: Linux test results in minutes without waiting
for GitHub Actions (cv's own release waits on exactly that today), and
memory and cores that are not the Mac's. Go and Zig can cross-compile Mac
binaries there; nothing there can test them.

Open points, none settled without the machine: whether a WSL2 distro stays
up with nobody signed in to Windows (earlier research found T3 needed a
signed-in session); Tailscale inside the distro, so the runner has its own
tailnet identity; the memory WSL2 is allowed (half the host's by default).

**`win`: native Windows.** A port, in four parts:

| Part | Work |
|---|---|
| Recipes | They are `sh` text. Run them under Git for Windows' `sh.exe` by default, so one recipe language serves every machine; a `[shell:]` annotation later. |
| Process trees | Job Objects in place of sessions and process groups. |
| The job system | The Windows runner does not need pools, the ledger or detached jobs: the runner daemon supervises each leg's cv directly. That needs the build engine to build without the job system, which is 🎯T50. |
| Files | Case-insensitive names (a snapshot with two names differing only in case is refused for Windows), symlinks, no executable bit, long paths, reserved names. Bytes are delivered exactly as on the Mac; no line-ending conversion. |

It is worth building when there is a named rule that needs Windows itself
(a Windows build of a game, a Windows test of a tool). CUDA does not need
it. Decision D5.

## 12. Rollout

Each slice ends in something that works and is checked.

| Slice | Target | State it reaches | Needs the owner? |
|---|---|---|---|
| 1 | 🎯T72.1 | A tree's snapshot materialises byte-identical elsewhere; a re-sync moves only what changed; measured on real repos. | No. **Ready to build.** |
| 1 | 🎯T72.2 | The owner's cvfiles resolve to the same graph on macOS and Linux, or the differences are listed. | No. Ready; independent. |
| 2 | 🎯T72.3 | A runner dials in, is known by its key, and receives only what its grant names. | No (tested on loopback). |
| 2 | 🎯T72.4 | A goal placed with `-on` runs on a connected runner as one leg and is an ordinary job to every cv surface. Proven with a second state directory and a Linux container on the Mac. | No. |
| 2 | 🎯T72.5 | A job whose runner goes away says so, loses no finished work, and is never called stopped before it is. | No. |
| 3 | 🎯T72.6 | A Go test goal runs on a second real machine over the tailnet. The first live journey. | **Yes**: Tailscale on the machine, the ACL, the enrolment gate (D1). |
| 4 | 🎯T72.7 | `[on:]` in cvfiles; runners publish what they offer; each node is placed or the job says why not. | No. |
| 4 | 🎯T72.8 | Placement follows each machine's free capacity; a runner with no reading or no headroom gets nothing. | No. |
| 5 | 🎯T72.9 | One job's graph runs across machines, files cross the cuts, provenance is recorded and `[provenance: local]` is enforced. | No. |
| 5 | 🎯T72.10 | A runner's disk stays inside its budget. | No. |
| 6 | 🎯T72.11 | A WSL2 runner on the Windows PC, unattended, unable to see the Windows drives. | **Yes**: the PC decision (D1). |
| 7 | 🎯T72.12 | A native Windows runner. | **Yes**: D5. |
| 7 | 🎯T72.13 | `[needs: gpu=]` and GPU pools. | No. |
| later | 🎯T72.14 | cvd and runners share state through sqlpipe. | **Yes**: D3. |
| later | 🎯T72.15 | A repository view on the runner, if a real rule needs git there. | No. |

Slice 2 is the first that runs a command on behalf of another process, so
authentication and grants are in it, not after it, even on loopback.

Version skew: the runner states its protocol version on connect. One the
coordinator cannot work with is shown in `cv -runners` as needing an
upgrade and gets no legs. Since an unknown annotation is a parse error, a
cvfile should gain `[on:]` only after the Mac's queued jobs have drained to
the new cv (🎯T69 and 🎯T70 record what stale waiters cost).

## 13. The hard problems

1. **The graph may differ between machines.** Compare complete typed
   graphs and their evaluation diagnostics before placement. A missing
   repository view or tool can remove a dependency, and a required probe
   that fails on both machines can leave matching but incomplete graphs.
   The needed-node loop serves only dependencies that are named.
2. **"What is on disk" is more than the tree.** Toolchains, global caches,
   local services, devices, ignored inputs and git state do not travel.
   `[on:]` makes each project say which rules do not need them, and the
   failure when it is wrong is "passes on the Mac, fails on the runner".
   The withheld list and snapshot facts in the log are the diagnosis; they
   will not always be enough. Adoption also costs cvfile changes: a gate
   written as one recipe has to be split before its tests can move.
3. **A runner's word is not proof.** Provenance is recorded and
   `[provenance: local]` exists, but a remote test result is believed
   because the machine is trusted, not because it was checked.
4. **Exactly once across a lost machine** is impossible (section 9).
5. **An unattended runner on Windows.** WSL2 lifetime with no session,
   sleep settings, updates that reboot. Unknown until tried on the PC.
6. **The Windows port** is four separate pieces of work, and the recipe
   shell is a compromise, not an answer.
7. **A slower machine can make a job slower.** Monkey Man runs Go tests at
   1.1 times the Mac's wall time when both are busy, and is short of
   memory. The first policy only offloads when the Mac cannot start the
   work at once; it needs measuring before it is trusted.
8. **Disk on runners.** Private caches once grew to 364 GB on the Mac.
   Budgets and eviction have to exist from the first real runner.
9. **The tailnet.** Neither machine is on it; the runner port needs an
   ACL; and it is not established what identity Tailscale Serve passes for
   a tagged device, or how it treats a request held open for hours.
10. **Two machines, one employer boundary.** Both candidate runners have
    employer-related material or jobs on them. The dedicated user and the
    `never` list are the answer, and they have to be right the first time.

## 14. What to prove before committing

| # | Prototype | Proves | Where |
|---|---|---|---|
| P1 | Snapshot and materialise the trees in section 1; time cold and incremental; compare byte for byte. | Sync is exact and cheap enough to ignore beside a gate of minutes. | The Mac. This is 🎯T72.1. |
| P2 | Resolve every goal of the 23 cvfiles on macOS and in a Linux container; diff node names and `[on:]`-relevant annotations. | Whether "the runner evaluates" is safe, and how much the needed-node loop will be used. | The Mac. This is 🎯T72.2. |
| P3 | Hold a long poll and move 1 GB through Tailscale Serve between two tailnet devices; read what identity the request carries. | The transport and the ACL story. | Needs a second tailnet device (the iPad or Fold will do for the transport half). |
| P4 | Run `go test ./...` for cv twice in a persistent workspace on Linux; compare the second run with a warm local run. | Workspaces keep tool caches warm. | A Linux container on the Mac. |
| P5 | On the PC: a dedicated distro with drives unmounted, a non-root user, a task that starts it at boot; reboot and sign out. | An unattended WSL2 runner that cannot see `C:\`. | The PC, after D1. |
| P6 | Link sqlpipe's Go binding beside `mattn/go-sqlite3` in cv on macOS and Linux. | Whether D3 is even open. | The Mac. Only if D3 says sooner. |

P1, P2 and P4 need no decision and no other machine.

## 15. Decisions for the owner

**D1. Which machine is the first real runner?**
Monkey Man is measured, the same OS as the Mac (no porting risk), and adds
little capacity. The Windows PC under WSL2 adds real capacity and Linux
results, and is waiting on your decision in the Windows PC report.
*Recommendation:* build against a container on the Mac (no decision
needed), enrol Monkey Man first, and enrol the PC's WSL2 runner after you
allow the hardware-only check there. A dedicated WSL distro with the
Windows drives unmounted keeps the runner's jobs away from what is on the
PC, but that is a containment you should accept knowingly, not one to
assume. Either machine needs you to install Tailscale on it and set the
ACL.

**D2. A rule needs a runner that is offline. Wait, fail or skip?**
*Recommendation:* wait up to 10 minutes (settable per rule), then fail
naming the runner. Never skip: a gate that quietly drops its Windows tests
is worse than one that fails.

**D3. sqlpipe for the state cvd and runners share: from the start, or
later?**
The schema is sqlpipe-shaped either way. Using the library from the start
dogfoods it and adds a C++ dependency and a second SQLite to cv's build on
every platform, Windows included, while sqlpipe is still changing its
interface. *Recommendation:* later. Ship the first live runner on the plain
exchange, run P6, then switch.

**D4. May a runner's result count, and may its files ship?**
*Recommendation:* a test result from a granted runner counts toward a gate
and is named in the attestation. A file built on a runner does not go into
a release: rules that sign or publish carry `[provenance: local]`. The
alternative, counting nothing from a runner toward a gate, would keep every
gate on the Mac and defeat the purpose.

**D5. Build the native Windows runner?**
*Recommendation:* not until there is a named rule that needs Windows
itself. WSL2 covers Unix builds, Linux tests and CUDA.

## 16. Choices made here that you may want to overrule

| Choice | Alternative |
|---|---|
| A rule with no `[on:]` runs on the Mac only. | Offload unmarked rules automatically. Rejected: only the project knows what a rule depends on. |
| The runner gets the tree, not the repository. | Ship `.git`. Rejected on size (up to 10 GB) and on what history holds. |
| The runner evaluates the cvfile. | Send expanded recipes. Rejected: Mac paths and Mac shell output would run on Linux. |
| One snapshot per job, taken at the first dispatch. | A fresh snapshot per leg. Rejected: two legs of one job would build different trees. |
| Each machine admits its own work. | One global scheduler on the Mac. Rejected: it would re-implement the ledger's queues over a link that drops. |
| Runners only dial in; one coordinator. | Any machine submits to any other. Out of scope. |
| A pool is local to the machine that runs the recipe. | Fleet-wide pools. Out of scope until something needs one. |

## 17. Not in this design

- Mac builds or tests anywhere but a Mac, beyond cross-compilation by Go
  and Zig.
- A hermetic, action-keyed remote cache.
- Runners that are not the owner's machines (cloud workers). The trust
  model assumes machines the owner controls on his tailnet.
- Agents running on a runner. A runner runs recipes, not agent sessions;
  T3 delegation to another machine is a separate facility.
