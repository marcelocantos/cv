# Stability

## Commitment

Version 1.0 represents a backwards-compatibility contract. After 1.0, breaking
changes to the CLI interface, cvfile syntax, build state format, or Go API
require a major version bump (which in this project means forking to a new
product). The pre-1.0 period exists to get these right.

## Interaction surface catalogue

Snapshot as of v0.20.0.

### CLI flags

Build flags:

| Flag | Type | Default | Stability |
|------|------|---------|-----------|
| `-B` | bool | `false` | **Stable** |
| `-C` | string | `""` | **Stable** |
| `-f` | string | `"cvfile"` | **Stable** |
| `-j` | int | `-1` (auto; `0` = no limit) | **Stable** |
| `-n` | bool | `false` | **Stable** |
| `-v` | bool | `false` | **Stable** |
| `--graph` | bool | `false` | **Stable** |
| `--help-agent` | bool | `false` | **Stable** |
| `--state` | bool | `false` | **Stable** |
| `--version` | bool | `false` | **Stable** |
| `--why` | bool | `false` | **Stable** |
| `--complete` | bool | `false` | **Needs review** — internal flag for shell completion; may be replaced by a subcommand or hidden flag |
| `--verify` | bool | `false` | **Needs review** — new in v0.9.0; errors on undeclared reads of in-graph targets and on envelope violations (DESIGN.md §11) |

Detached jobs, pools and the daemon (all **Needs review** — added since v0.10; the
job, pool and notice flags are still settling):

| Flag | Type | Default | Notes |
|------|------|---------|-------|
| `-d` | bool | `false` | shorthand for `--detach` |
| `--detach` | bool | `false` | run as a detached job; print a job id and return |
| `--wait` | bool | `false` | `cv -wait ID` waits for a job and exits with its status; with `-d`, starts, waits and exits with its status |
| `--status` | bool | `false` | list detached jobs |
| `--log` | job id | `""` | print a job's log |
| `--follow` | job id | `""` | stream a job's log until it ends |
| `--cancel` | job id | `""` | stop a job and its recipes |
| `--resume` | bool | `false` | restart interrupted jobs, or the ids given as arguments |
| `--resume-on-start` | bool | `true` | with `--daemon`, resume interrupted jobs at startup |
| `--guard-shell` | path | `~/.config/safesh/safesh` | with `--daemon`, the guard shell for jobs submitted from inside the guard |
| `--clean-jobs` | bool | `false` | delete records of jobs that are not running |
| `--redact-jobs` | bool | `false` | take secret environment values out of job records written before cv withheld them |
| `--watch-jobs` | bool | `false` | print where every detached job stands as a line of JSON, again whenever that changes, until stopped; read-only (cv-jobfacts publishes it) |
| `--open` | bool | `false` | open a job's live page in the browser |
| `--json` | bool | `false` | JSON output for `--status` and `--pools` |
| `--label` | string | `""` | with `-d`, name the job |
| `--about` | string | `""` | with `-d`, describe what the job is for |
| `--baseline` | bool | `false` | write this machine's measurements of the cvfile's rules into `<cvfile>.baseline.json`; faster times go in, slower ones only with `--reason`, which is logged (🎯T43) |
| `--baseline-check` | bool | `false` | fail if `<cvfile>.baseline.json` loosens a floor or a time, in the last commit or the working copy, without a logged reason |
| `--reason` | string | `""` | with `--baseline`, why slower times are accepted |
| `--meta` | `KEY=VALUE` (repeatable) | none | with `-d`, attach metadata; with `--status`, filter on it |
| `--pool` | string | `""` | hold a slot in a pool when running an ad-hoc command after `--` |
| `--pools` | bool | `false` | show pools, holders and waiters |
| `--priority` | int | `0` | standing in pool queues; higher is admitted first |
| `--needs` | string | `""` | machine capacity required for an ad-hoc command after `--` (e.g. `mem=8G cpu=4`) |
| `--webhook` | URL | `""` | POST a completion notice when a detached job ends (or `CV_WEBHOOK_URL`) |
| `--webhook-token` | string | `""` | bearer token for `--webhook` (or `CV_WEBHOOK_TOKEN`) |
| `--no-notify` | bool | `false` | disable automatic end-of-job notifications |
| `--daemon` | bool | `false` | run the thin cv daemon on `cvd.sock` |
| `--mcp` | addr | `""` | serve the read-only MCP interface on a loopback address |
| `--observe` | bool | `false` | run one pass of the notice observer |
| `--observe-dry-run` | bool | `false` | with `--observe`, print findings and file nothing |
| `--observe-follow` | duration | `1h` | with `--observe`, how long a thread has to answer a failure |
| `--observe-grace` | duration | `10m` | with `--observe`, delay after a job ends before its notice is judged |
| `--observe-since` | duration | `0` | with `--observe`, backfill jobs that ended within this long |

Positional arguments:

| Form | Stability |
|------|-----------|
| `target` | **Stable** |
| `target:config1+config2` | **Needs review** — config composition syntax may evolve |
| `var=value` | **Stable** |

### Cvfile syntax

#### Variable assignments

| Syntax | Stability |
|--------|-----------|
| `name = value` | **Stable** |
| `name += value` | **Stable** |
| `name ?= value` | **Stable** |
| `lazy name = expr` | **Stable** |

Recursive definitions (`foo = $foo bar`) are a parse error — **Stable**.

#### Variable references

| Syntax | Stability |
|--------|-----------|
| `$name` | **Stable** |
| `${name}` | **Stable** |
| `$$` (literal `$`) | **Stable** |
| `$[func args]` | **Stable** |
| `$(...)` (shell passthrough) | **Stable** |
| `$name.dir`, `$name.file` (properties) | **Stable** |
| `$src:.c=.o` (substitution refs) | **Stable** |

#### Rules

| Feature | Syntax | Stability |
|---------|--------|-----------|
| Basic rule | `target: prereqs\n\trecipe` | **Stable** |
| Multi-output | `a b: prereqs` | **Stable** |
| Order-only prereqs | `target: normal \| order-only` | **Stable** |
| Tasks | `!name: prereqs` | **Stable** |
| Pattern rules | `build/{name}.o: src/{name}.c` | **Stable** |
| Constrained captures (glob) | `{name:c,cc,cpp}` | **Needs review** — syntax may evolve |
| Constrained captures (regex) | `{name/\d+}` | **Needs review** — syntax may evolve |
| `[keep]` annotation | `target [keep]: ...` | **Stable** |
| `[fingerprint: cmd]` annotation | `target [fingerprint: cmd]: ...` | **Stable** |
| `[deps: <format>]` annotation | `target [deps: gcc\|makefile\|msvc\|json\|lines\|trace]: ...` (DESIGN.md §11) | **Needs review** — new in v0.9.0. `trace` is Linux-only (strace); macOS returns a clear "not yet implemented" error. |
| `[scan: <cmd>]` annotation | `target [scan: cc -M -MG $input]: ...` (DESIGN.md §11) | **Needs review** — new in v0.9.0. Cheap pre-pass that produces schedulable soft edges before the heavy recipe. Runs as part of its rule, only when the rule is stale, and never under `-n`; its result is recorded and reused while its command and inputs are unchanged. |
| `[scan-format: <format>]` annotation | defaults to `gcc`. Same formats as `[deps: …]`. | **Needs review** — new in v0.9.0 |
| `[writes: <spec>]` annotation | `target [writes: manifest path/to/manifest]: ...` or `[writes: trace]` (Linux only, strace). DESIGN.md §11. | **Needs review** — new in v0.9.0 |
| `[reads: <glob>…]` annotation | declared read envelope; cv warns (or errors under `--verify`) when discovered reads fall outside the globs. | **Needs review** — new in v0.9.0; supports simple `*` and `**` globs. |
| `[pool: <name>]` annotation | `target [pool: lab]: ...` — recipe holds a slot in a machine-wide pool | **Needs review** — added since v0.10 |
| `[needs: <spec>]` annotation | `target [needs: mem=8G cpu=4]: ...` — machine capacity required before the recipe starts | **Needs review** — added since v0.10 |
| `[preempt: kill\|pause\|never]` annotation | whether a higher-priority waiter may preempt the recipe | **Needs review** — added since v0.10 |
| `[once]` annotation | task runs once until its inputs change; downstream rules see a run stamp | **Needs review** — added since v0.10 |
| `[gate: "prompt"]` annotation | human gate: the rule waits for an owner decision (DESIGN.md §12) | **Needs review** — added since v0.10 |
| `[until: <cmd>]` annotation | check command that satisfies a gate; requires `[gate:]` | **Needs review** — added since v0.10 |
| `[gate-timeout: <dur>]` annotation | bounds how long a gate waits; requires `[gate:]` | **Needs review** — added since v0.10 |
| `<cvfile>.baseline.json` | a rule's committed expectations: `floor` and `reason` (the least its work needs across the machine's cores), `volume` (what a unit of work is and the command that counts it), `best` and `typical` (time, volume, commit, date, machine), and `changes` (every loosening, with its reason). A floor counts only as committed at git HEAD (the lower of HEAD's and the working copy's). A job far over its floor, or drifting from the committed typical per unit or in total, nudges its T3 thread once (🎯T43) | **Needs review** — new |
| Unknown bracketed annotation | `target [bogus]: ...` is a parse error naming the known annotations | **Needs review** — new in v0.21; previously became a target name |
| Recipe prefix `@` (silent) | **Stable** |
| Recipe prefix `-` (ignore errors) | **Stable** |
| Inline comments | `target: dep # comment` | **Stable** |

#### Automatic variables

| Variable | Stability |
|----------|-----------|
| `$target` | **Stable** |
| `$input` | **Stable** |
| `$inputs` | **Stable** |
| `$changed` | **Stable** |
| `$stem` | **Stable** |
| `$depfile` (set when rule has `[deps: …]`) | **Needs review** — new in v0.9.0 |

#### Include directives

| Form | Stability |
|------|-----------|
| `include path.cv` (unscoped) | **Stable** |
| `include dir/cvfile as alias` (scoped) | **Stable** |
| `include {path}/cvfile as {path}` (pattern discovery) | **Stable** |
| `include std/*.cv` (embedded stdlib) | **Stable** |

#### Conditionals

| Feature | Stability |
|---------|-----------|
| `if $var == value` / `elif` / `else` / `end` | **Stable** |
| Operators `==`, `!=` | **Stable** — additional operators (e.g. regex match) may be added |

#### Loops

| Feature | Stability |
|---------|-----------|
| `for var in $list:` / `end` | **Needs review** — syntax settled but limited testing in complex scenarios |

#### User-defined functions

| Feature | Stability |
|---------|-----------|
| `fn name(params): return expr` | **Needs review** — single-expression body may be too limiting; multi-line functions may be needed |
| `$[name args]` invocation | **Stable** |

#### Config blocks

| Feature | Stability |
|---------|-----------|
| `config name:` block | **Needs review** — overall design may evolve |
| `excludes other` | **Needs review** |
| `requires target` | **Needs review** |
| Variable assignments in config | **Stable** |

#### Built-in functions

| Function | Stability |
|----------|-----------|
| `$[wildcard pattern]` | **Stable** |
| `$[shell command]` | **Stable** |
| `$[patsubst pat,repl,text]` | **Stable** |
| `$[subst from,to,text]` | **Stable** |
| `$[filter pattern,text]` | **Stable** |
| `$[filter-out pattern,text]` | **Stable** |
| `$[dir paths]` | **Stable** |
| `$[notdir paths]` | **Stable** |
| `$[basename paths]` | **Stable** |
| `$[suffix paths]` | **Stable** |
| `$[addprefix prefix,list]` | **Stable** |
| `$[addsuffix suffix,list]` | **Stable** |
| `$[sort list]` | **Stable** |
| `$[word n,list]` | **Stable** |
| `$[words list]` | **Stable** |
| `$[strip text]` | **Stable** |
| `$[findstring needle,haystack]` | **Stable** |
| `$[if cond,then,else]` | **Stable** |

### Standard library (`std/*.cv`)

| File | Variables | Rules/Tasks | Stability |
|------|-----------|-------------|-----------|
| `std/c.cv` | `cc`, `cflags`, `ldflags`, `ar` | `{name}.o [deps: gcc]: {name}.c` | **Stable** — recipe now emits `-MMD -MF $depfile` (v0.9.0) |
| `std/cxx.cv` | `cxx`, `cxxflags`, `ldflags` | `{name}.o [deps: gcc]: {name}.cc` | **Stable** — recipe now emits `-MMD -MF $depfile` (v0.9.0) |
| `std/go.cv` | `go`, `goflags` | `!build`, `!test`, `!vet` | **Needs review** — may need more tasks (e.g. `!lint`, `!fmt`) |

### Build state format (`.cv/state.json`)

```json
{
  "targets": {
    "<path>": {
      "recipe_hash": "<sha256-hex>",
      "input_hashes": {"<prereq>": "<sha256-hex>"},
      "output_hash": "<sha256-hex>",
      "fingerprint_hash": "<sha256-hex>",
      "prereqs": ["<prereq>"],
      "discovered_prereqs": ["<discovered-path>"],
      "discovered_input_hashes": {"<discovered-path>": "<sha256-hex>"},
      "run_stamp": "<stamp>",
      "discovered_outputs": ["<written-path>"],
      "discovered_output_hashes": {"<written-path>": "<sha256-hex>"},
      "scan_hash": "<sha256-hex>",
      "scan_input_hashes": {"<path-the-scan-read>": "<sha256-hex>"},
      "scan_result": ["<path-the-scan-found>"]
    }
  }
}
```

`output_hash` is checked: a target edited outside the build is rebuilt.
`run_stamp` identifies a run of a `[once]` task; `discovered_outputs*` are set
only for rules with `[writes: …]`; `scan_*` only for rules with `[scan: …]`. Empty fields are omitted.

Config-specific state: `.cv/state-<config1>-<config2>.json`.
Per-target depfiles emitted by `[deps: …]` rules: `.cv/deps/[<config>/]<target>.d`
(written by the recipe, parsed and removed by cv after a successful run).

Stability: **Needs review** — format is functional but may gain fields (e.g. build timestamps, output size). Existing fields are unlikely to change.

### Machine-wide ledger

`~/.local/state/cv/ledger.db` (SQLite) records detached jobs, pool holders and
notices. The schema is versioned (`ledgerSchemaVersion`, currently 10); an older
cv refuses a newer schema. Schema 10 added `job_id`: every job id is reserved
there with a uid before the job's directory is made, and a reservation is
never changed or deleted, so an id is one job's for good. A job's `result`
and `cancelled` files name that uid with the attempt and the lease, and for
a job with a reserved id one that does not is not an ending (the job shows
as interrupted, with a note). `cv --watch-jobs` opens the ledger read-only:
it does not create or migrate one, and says so when the ledger is missing
or at another schema. Moving from schema 9 is a cutover:
`docs/upgrade-schema-10.md`.

Stability: **Needs review** — added since v0.10; schema migrates forward only.

### Pool configuration (`~/.config/cv/pools.yaml`)

Maps pool names to sizes; an unlisted pool admits one job at a time. The
directory honours `$CV_CONFIG_HOME`, then `$XDG_CONFIG_HOME/cv`.

Stability: **Needs review** — added since v0.10.

### Job notifications

| Surface | Stability |
|---------|-----------|
| Webhook: POST of JSON `{event, job_id, state, exit_code, dir, args, attempts, created, finished, log_path}` with optional bearer token | **Needs review** — added since v0.10; fields may be added |
| T3 Code thread notice (`t3 thread send`) for jobs started from a T3 thread | **Needs review** — added since v0.10 |

### MCP server (`--mcp`)

Read-only, Streamable HTTP, loopback only, at `http://ADDR/mcp`. Tools:
`cv_jobs`, `cv_job`, `cv_support`.

Stability: **Needs review** — added since v0.10; tool names and output shapes may change.

### Daemon socket (`cvd.sock`)

`cv --daemon` listens on `cvd.sock` under the state home (override with
`CV_DAEMON_SOCKET`) to start jobs and answer waits. When it is down, cv starts
the job itself and polls.

Stability: **Needs review** — added since v0.10; the wire protocol is internal.

### Guarded jobs

A job submitted with `-d` from inside the guard shell's kernel guard (safesh's
sandbox, detected on macOS; no other sandbox marks a job), or asked for with
`CV_GUARDED=1`, is marked `guarded` in its record, and every command it starts
runs through the guard shell instead of `sh`. A guarded job with no guard
shell does not start, a resume from inside the guard marks the job, and cvd
refuses a start or resume request without the current guard protocol number.
Where the installed guard shell is too old to mark its guard, a job from
inside any sandbox is guarded, and cv says why. See "Guarded jobs" in `agents-guide.md`.

Stability: **Needs review** — new; not yet security-reviewed or released.

### Go exported API

cv is primarily a CLI tool. The Go API is exported for testability and potential embedding but is not the primary interface.

| Symbol | Stability |
|--------|-----------|
| `Parse(io.Reader) (*File, error)` | **Stable** |
| `BuildGraph(*File, *Vars, *BuildState, []string) (*Graph, error)` | **Needs review** — signature may change as features are added |
| `NewExecutor(*Graph, *BuildState, *Vars, *ExecutorArgs)` | **Needs review** — takes an options struct (`ExecutorArgs`); fields may be added |
| Job, ledger, pool and notice APIs (`Job*`, `Ledger`, `Lease`, `NotifySpec`, …) | **Fluid** — internal to the CLI, exported for `cmd/cv` |
| `NewVars() *Vars` | **Stable** |
| `Vars.Get`, `Set`, `Expand`, `Clone`, etc. | **Stable** |
| `LoadState(string) *BuildState` | **Stable** |
| `BuildState.IsStale`, `WhyStale`, `Record`, `Save` | **Stable** |
| `NewHashCache() *HashCache` | **Stable** |
| AST types (`File`, `Rule`, `VarAssign`, etc.) | **Needs review** — fields may be added |
| `Graph.Resolve` returns unexported `*resolvedRule` | **Fluid** — exported method with unexported return type is a design issue |
| `Graph.Targets`, `Tasks`, `ConfigNames`, `DefaultTarget` | **Stable** |
| `Graph.PrintGraph`, `WhyRebuild` | **Stable** |
| `AgentsGuide string` | **Stable** |
| `ParsePattern(string) (Pattern, bool, error)` | **Needs review** — may become internal |

### Shell completions

| File | Stability |
|------|-----------|
| `completions/cv.bash` | **Stable** — tracks CLI flags; `TestCompletionsOfferEveryFlag` checks it against `cv -help` |
| `completions/cv.zsh` | **Stable** — tracks CLI flags; `TestCompletionsOfferEveryFlag` checks it against `cv -help` |

## Gaps and prerequisites for 1.0

- **`Graph.Resolve` return type**: Returns unexported `*resolvedRule`. Either export the type or unexport the method.
- **`NewExecutor` signature**: already an options struct (`ExecutorArgs`); confirm the field set before locking it in.
- **`BuildGraph` signature**: May need additional parameters as features grow — consider an options struct.
- **Config composition**: The `target:config1+config2` CLI syntax and config block semantics need more real-world usage before locking in.
- **Constrained captures**: Glob and regex constraint syntax (`{name:glob}`, `{name/regex}`) needs more usage to confirm the design.
- **Loop syntax**: `for var in $list:` — functional but limited testing in complex real-world cvfiles.
- **User-defined functions**: Single-expression body (`fn name(params): return expr`) may prove too limiting. Multi-line function bodies may be needed.
- **Error messages**: Parse and build error messages should include file path (not just line number) for multi-file projects.
- **Test coverage**: Config blocks, loops, and user-defined functions have limited integration tests.
- **Documentation**: DESIGN.md is comprehensive but some newer features (inline comments, `-C` flag) may not be fully documented.

## Out of scope for 1.0

- **Parallel recipe execution within a single rule** (e.g. multi-command recipes where lines are independent).
- **Remote build caching** (shared `.cv/` state across machines).
- **Watch mode** (automatic rebuilds on file change).
- **Plugin system** for custom functions beyond `fn`.
- **Windows native support** — builds cross-compile for Windows but native path handling (`\`) is deferred.
