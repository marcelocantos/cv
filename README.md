# cv

A build tool with Make's dependency-graph model, minus 48 years of
accumulated pain.

cv keeps what works — dependency DAGs, parallel execution, only stale
targets rebuilt — and fixes what doesn't: content hashing instead of
timestamps, clean syntax, no tab-vs-space traps, no `$$` escaping, no
implicit rules.

See [DESIGN.md](DESIGN.md) for the full specification. There is also an
[agents guide](agents-guide.md) optimized for AI coding assistants.

## Why cv?

Make's core model is excellent. The rest of it is a source of friction:
timestamps lie after `git checkout` and CI cache restores, `$$` escaping
trips everyone up, incremental builds break when you change a flag or
delete a source file, and recursive make hides dependencies across
directories. cv fixes all of this — content hashing, clean syntax,
a build database that tracks everything, and a single dependency graph
across the whole project — while keeping the model that works.

[See the detailed analysis.](docs/why-cv.md)

## Install

```
go install github.com/marcelocantos/cv/cmd/cv@latest
```

Building cv needs a C compiler: it links SQLite through cgo, for the
ledger behind `[pool:]`.

## Quick start

Create a file called `cvfile`:

```
greeting = world

hello.txt: name.txt
    echo "Hello, $(cat $input)!" > $target

name.txt:
    echo $greeting > $target
```

Build it:

```
$ cv
$ cat hello.txt
Hello, world!
```

Only stale targets rebuild. Change `greeting` in the cvfile and run `cv`
again — both targets rebuild because the recipe changed. Change
`name.txt` by hand — only `hello.txt` rebuilds because cv tracks content
hashes, not timestamps.

## Key differences from Make

| Make | cv |
|---|---|
| Tabs required | Any whitespace |
| `$@`, `$<`, `$^` | `$target`, `$input`, `$inputs` |
| `$(func ...)` overloaded | `$[func ...]` for cv, `$(...)` for shell |
| `$$` in recipes | Not needed — `$(...)` is always shell |
| `.PHONY: clean` | `!clean:` |
| Timestamp-based | Content hash-based |
| Implicit rules | `include std/c.cv` (opt-in) |
| `%` patterns | `{name}` named captures |
| `.DELETE_ON_ERROR` | Default behaviour |
| `.ONESHELL` | Default behaviour |
| `-include *.d` / `-MP` ritual | `[deps: gcc]` annotation; deleted headers self-heal |

## Mini tutorial

### Variables

```
cc = gcc
cflags = -Wall -O2
cflags += -Werror
```

All assignments are immediate. Use `lazy` for deferred evaluation:

```
lazy version = $[shell git describe --tags]
```

### Rules and patterns

```
build/{name}.o: src/{name}.c
    $cc $cflags -c $input -o $target
```

Named captures (`{name}`) replace Make's `%`. Parent directories of
targets are created automatically. The entire recipe runs as one
`sh -c` invocation with `set -e`.

### Tasks

```
!test: build/app
    ./$input --self-test

!clean:
    rm -rf build/ .cv/
```

The `!` prefix means "always run, this isn't a file."

### Human gates

```
!deploy [gate: "Ship build $version to the store?"]: build
    ./upload build

!use-mail [gate: "Grant cv Full Disk Access"] [until: test -r "$$HOME/Library/Mail"]:
    ./index-mail
```

A gated rule waits, when it is ready, until its `[until:]` check succeeds
or the user answers proceed or stop, from a macOS notification or the
job's page. Only the user answers a gate; agents are told not to, and
every answer is logged with where it came from. For notifications, run
`cv gate-app` in this repo once (it builds the helper app). See
DESIGN.md, "Human gates".

### Configs

```
config debug:
    cflags += -O0 -g
end

config release:
    excludes debug
    cflags += -O2 -DNDEBUG
end
```

```
$ cv test:debug          # debug build
$ cv test:debug+asan     # compose configs
```

### Parallel builds

```
$ cv -j0 test            # no limit on parallel recipes
$ cv -j8 test            # 8 jobs
```

### Diagnostics

```
$ cv --why build/app     # explain why a target is stale
$ cv --graph build/app   # print dependency graph (DOT format)
$ cv -n test             # dry run
```

### Discovered dependencies (no `-MMD` ritual)

`include std/c.cv` gets correct header tracking with no `-include *.d`
and no `-MP` ceremony. The standard library annotates the compile rule
with `[deps: gcc]`; cv hands the compiler a depfile path in `$depfile`,
reads it after each compile, folds the discovered prereqs into the
content-hashed build database, then deletes the depfile. Deleted
headers self-heal — a missing recorded header is "changed," not
"missing input," so the very rebuild it triggers also drops the stale
edge.

For tools without a depfile, an `[scan: <cmd>]` pre-pass or
`[deps: trace]` (Linux only, via strace) provides the same model. See
[DESIGN.md §11](DESIGN.md#11-discovered-dependencies) for the full
semantics, [`docs/discovered-dependencies.md`](docs/discovered-dependencies.md)
for the rationale and prior art.

## Flags

| Flag | Meaning |
|------|---------|
| `-f FILE` | Read FILE instead of `cvfile` |
| `-j N` | Parallel jobs (`-1`=auto, `0`=all cores) |
| `-v` | Verbose |
| `-n` | Dry run |
| `-B` | Unconditional rebuild |
| `--why` | Explain staleness |
| `--graph` | Print dependency subgraph |
| `--state` | Show build database entries |
| `--verify` | Error on undeclared reads of in-graph targets (DESIGN.md §11) |
| `--priority N` | Standing in `[pool:]` and `[needs:]` queues: higher is admitted first |
| `-d`, `--detach` | Run as a job that outlives the calling session; prints a job id |
| `--pool NAME`, `--needs SPEC` | Pool slot and machine-capacity gate for an ad-hoc command after `--` |
| `-label NAME`, `-about TEXT`, `-meta KEY=VALUE` | With `-d`: name the job, say what it is for, and attach metadata (repeatable). cv also records the T3 thread, Claude or Codex session, or parent job that started it. `cv -status ID` shows it all; `cv -status -meta K=V` filters |
| `-baseline [-reason WHY]`, `-baseline-check` | Write this machine's measured times for the cvfile's rules into `<cvfile>.baseline.json`. Check pending commits and working changes for exact change log entries for loosened floors, timings, machine changes, and volume changes. A detached job far over its floor, or drifting from its committed timing, nudges its T3 thread. |
| `-no-cause ID -note TEXT [TARGET]` | Answer a floor nudge after investigating it. If the same work still exceeds its limit on a later run, MCP `cv_jobs` with `attention: true` shows the gap and the note. A successful run within the limit clears it. |
| `-baseline -accept-gap RULE -reason WHY` | Record an escalated time and the reason in the baseline's change log. Committing the entry clears the mark. |
| `--webhook URL`, `--webhook-token TOK` | POST JSON completion notice when a detached job ends (or `CV_WEBHOOK_URL`/`CV_WEBHOOK_TOKEN`) |
| `--status`, `--pools`, `--json` | Inspect detached jobs, machine-wide pools, and queued waiters |
| `--log ID`, `--follow ID`, `--wait ID`, `--cancel ID` | Read logs, wait for completion, or stop a detached job |
| `-d -wait` | Start a detached job, print its id, and wait for it. This or a later `-wait ID` in the original T3 thread collects its pending notice only after reporting the result. A coordinator thread (`~/.config/cv/coordinators`) is not told of a job that succeeded while another thread waited. |
| `--resume [ID...]` | Restart interrupted jobs; finished rules are skipped |
| `--daemon` | Run the thin restart-safe daemon on `cvd.sock` |
| `--guard-shell PATH` | With `--daemon`, the guard shell that runs the commands of a job submitted from inside a sandbox (default `~/.config/safesh/safesh`) |
| `-observe` | One pass of the notice observer: are ended jobs' T3 notices in their threads, and answered? Files actionable findings in cv's ledger |
| `-mcp ADDR` | Serve the read-only MCP interface (`cv_jobs`, `cv_job`, `cv_support`) at `http://ADDR/mcp` on loopback, and live job pages at `http://ADDR/jobs/<id>`; with `--daemon`, alongside it |
| `-open` | With `-d`, open the new job's live page in the browser; alone (`cv -open ID`), an existing job's. A detached command submitted after `--` reports steps by printing `::step <text>` lines |

## Reporting problems

Open an issue at https://github.com/marcelocantos/cv/issues. An agent on
a machine running cv's MCP server can call `cv_support`, which gives the
route into cv's own ledger and what evidence to include (see "Reporting a
problem with cv" in `cv -help-agent`).

## License

Apache 2.0 — see [LICENSE](LICENSE).
