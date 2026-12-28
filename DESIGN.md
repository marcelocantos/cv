# cv Design Spec

A build tool with Make's dependency-graph model, minus 48 years of
accumulated pain.

## Philosophy

Same execution model as Make: a declared dependency DAG, recipes that
produce targets from prerequisites, parallel execution, only stale
targets rebuilt. What changes: content hashing, sane defaults, clean
syntax, first-class support for things Make bolted on after the fact.

cv is not a radical reimagination. It is Make with the mistakes fixed.

---

## 1. Variables

### Assignment

```
cc = gcc                        # immediate (always)
cflags = -Wall -O2              # immediate
cflags += -Werror               # append
lazy version = $[shell git describe]   # explicit deferred evaluation
```

All assignments are immediate by default. `lazy` defers evaluation
until first use. Recursive definitions (`foo = $foo bar`) are a
parse error.

### Reference

`$name` references a variable. Multi-character names work without
delimiters — there is no single-character parse rule. `$foo` means
the variable `foo`, not `$(f)` followed by `oo`.

`${name}` delimits when the variable is adjacent to identifier
characters: `${foo}bar`.

### Sigil summary

| Syntax | Meaning | Context |
|--------|---------|---------|
| `$name` | Variable reference | Everywhere |
| `${name}` | Variable reference (delimited) | Everywhere |
| `$[func args]` | cv function call | Everywhere |
| `$(...)` | Shell command substitution | Recipes (passed through to shell) |

`$name` and `${name}` are expanded by cv everywhere. `$[...]` is
expanded by cv everywhere. `$(...)` is **never** interpreted by cv —
it is passed through verbatim to the shell. This eliminates the `$$`
escaping dance that Make requires for shell commands in recipes.

### Substitution references

```
obj = $src:.c=.o
```

Replaces the suffix `.c` with `.o` in every word of `$src`.

### Environment

All variables are environment variables. Recipes see them without
`export`. Command-line overrides beat cvfile assignments beat
inherited environment. One rule, no flags.

```
$ cv cc=clang test        # overrides cc for this invocation
```

### Conditional assignment

```
csp_include ?= include          # set only if not already defined
```

---

## 2. Rules

```
build/{name}.o: src/{name}.c
    $cc $cflags -c $input -o $target
```

- **Indentation:** any whitespace (spaces or tabs).
- **Single shell:** the entire recipe block runs as one `sh -c`
  invocation with `set -e`. `cd` persists across lines. No `\`
  continuation needed for multi-line logic.
- **Auto-mkdir:** parent directories of targets are created
  automatically.
- **Delete on error:** if a recipe fails, the partial target is
  removed. This is Make's `.DELETE_ON_ERROR`, but default.
- **Line continuations:** a trailing `\` joins the next line, for
  readability of long variable values or prerequisite lists.

### Recipe prefixes

| Prefix | Meaning |
|--------|---------|
| `@`    | Silent — don't echo this line |
| `-`    | Ignore errors on this line |

### Automatic variables

| Name | Meaning |
|------|---------|
| `$target` | Target being built |
| `$input` | First prerequisite |
| `$inputs` | All prerequisites (space-separated) |
| `$changed` | Prerequisites that changed since last build |
| `$stem` | Matched stem (single-capture shorthand) |
| `$target.dir` | Directory part of target |
| `$target.file` | Filename part of target |

No `$@`, `$<`, `$^`. One set of names.

### Shell interop

`$(...)` in recipes is shell command substitution, not cv expansion.
cv variables and shell variables coexist naturally:

```
build/app: $obj
    commit=$(git rev-parse --short HEAD)
    date=$(date +%Y-%m-%d)
    $cxx -DCOMMIT="\"$commit\"" -DDATE="\"$date\"" -o $target $inputs
```

`$cxx`, `$target`, `$inputs` are cv variables (expanded before the
shell sees the script). `$(git ...)` and `$(date ...)` are shell
command substitution (passed through verbatim). cv functions are
available in recipes via `$[...]`:

```
build/report: $obj
    echo "building $[words $inputs] objects"
    $cxx -o $target $inputs
```

### Order-only prerequisites

Prerequisites after `|` establish build ordering without triggering
rebuilds:

```
build/{name}.o: src/{name}.c | build/
    $cc $cflags -c $input -o $target
```

The `build/` directory is created before the recipe runs, but
changes to it do not make the target stale. Order-only prerequisites
are excluded from `$inputs`, `$input`, and `$changed`.

Use cases: directory creation, tool installation, any dependency
where existence matters but content does not.

---

## 3. Tasks

```
!clean:
    rm -rf build/ .cv/

!test: build/app
    ./build/app --self-test

!deploy: build/app.img
    docker push myapp:latest
```

The `!` prefix declares "this is an action, not a file." Tasks always
run when requested — there is no staleness check. In prerequisite
position, tasks are referenced by name without `!`:

```
!test-dist: test test:dist
```

### Tasks done once

```
!deploy [once]: build/app.img
    docker push myapp:latest

!smoke [once]: deploy
    ./run-smoke
```

`[once]` makes a task remember that it succeeded. It is up to date when
it has run successfully and its recipe, prerequisite set and prerequisite
content are unchanged since. It produces no file and cv does not look
for one. A failed recipe is not recorded.

Where a `[once]` task is itself a prerequisite, a fresh run of it counts
as a change, so `smoke` above re-runs whenever `deploy` does. A plain
task has no record, so anything downstream of one always runs.

`[once]` is rejected on a file rule: there, a missing output file means
the recipe did not do its job. For state that lives outside the file
system, use `[fingerprint: …]` (§7).

---

## 4. Patterns

Named captures replace Make's `%`:

```
build/{name}.o: src/{name}.c
    $cc $cflags -c $input -o $target
```

Same name on both sides means values must match. Multiple captures
are allowed:

```
build/{arch}/{config}/{name}.o: src/{name}.c
    ${cc_$arch} ${cflags_$config} -c $input -o $target
```

Captures bind when a target is requested. Requesting
`build/arm64/release/foo.o` binds `arch=arm64`, `config=release`,
`name=foo`. Capture values are available as variables in the recipe.

Captures must not contain `/` — each capture matches within a single
path segment.

### Constrained captures

Captures can be restricted with glob or regex constraints:

```
# Glob — comma-separated alternatives, shell wildcards
src/{name}.{ext:c,cc,cpp}
build/{name:test_*}.o: test/{name}.cc

# Regex — full regular expression
v{ver/\d+\.\d+}/release.tar.gz
build/{name/[a-z]\w+}.o: src/{name}.c
```

`{name:glob}` uses shell glob syntax (`*`, `?`, `[...]`) with `,` for
alternation. `{name/regex}` uses Go regular expressions. Both still
enforce the no-`/` rule. Unconstrained `{name}` is unchanged.

### Multiple matching patterns

When several pattern rules match a target, every rule with no recipe
is merged. It only adds prerequisites. It does not compete with a
producer and it cannot suppress one.

An explicit rule always wins over patterns. A recipe is viable when cv
can build all its prerequisites, including order-only ones. The same
selection applies recursively, with existing files as leaves. A cycle
cannot supply a file.

After a file recipe runs, every declared output must exist or the build
fails. Tasks and recipe-free aliases need no file. A custom fingerprint
identifies a non-file output (§7).

Two viable recipes for one target is an error. More than one recipe
when none of them is viable is an error too. A single recipe that is
not yet viable is still used, so the build names the missing
prerequisite.

```
{name}.o: {name}.c
    $cc $cflags -c $input -o $target

{name}.o: {name}.h       # adds header dependency, no recipe
```

---

## 5. Multi-output rules

```
gen/{name}.pb.h gen/{name}.pb.cc: proto/{name}.proto
    protoc --cpp_out=gen/ $input
```

Multiple targets on the left of `:` means one invocation produces
all outputs. Always. No ambiguity, no special syntax.

The build database tracks all outputs together. If any output is
missing or stale, the recipe runs once. The `$target` variable
refers to the first listed target.

---

## 6. Configs

Named configurations for build variants. Configs compose.

### Declaration

```
config debug:
    cxxflags += -O0 -g -DDEBUG

config release:
    excludes debug
    cxxflags += -O2 -DNDEBUG

config asan:
    cxxflags += -fsanitize=address -fno-omit-frame-pointer
    ldflags += -fsanitize=address

config dist:
    requires dist
    csp_include = dist
```

### Properties

| Property | Meaning |
|----------|---------|
| `excludes <config>` | Mutual exclusion. `cv test:debug+release` is an error. |
| `requires <target>` | Prerequisite. Ensures the named target has been built before any `:config` builds proceed. |
| Variable assignments | Override or append to base variables. |

### Usage

```
$ cv test              # base config
$ cv test:debug        # debug config
$ cv test:debug+asan   # debug + asan composed
$ cv test:dist         # test against distribution build
```

### Composition

`:` separates target from config. `+` combines configs. Configs
stack left-to-right: `test:debug+asan` applies `debug` overrides,
then `asan` on top. `+=` accumulates; `=` from a later config
overrides an earlier one.

### Build directory

cv auto-derives the build directory by appending config names to the
base `builddir`:

```
builddir = build
# cv test:debug+asan → builddir = build-debug-asan
```

The build database tracks each config combination independently.

---

## 7. Build database

Stored in `.cv/` (like `.git/`). Tracks per target:

- **Prerequisite set.** If the set changes — additions or deletions —
  the target is stale. Delete a source file? Prerequisite set changed.
  Rebuild.
- **Recipe text** (after variable expansion). Change `-O2` to `-O0`?
  Recipe changed. Rebuild. Change a comment in the cvfile? Recipe
  unchanged. No rebuild.
- **Input fingerprints.** Content hash (SHA-256) of each prerequisite
  at last build time. Modify a file then revert? Hash matches. No
  rebuild. Extract an unchanged file from a new archive? Hash
  matches. No rebuild. Timestamps lie after git operations, archive
  extraction, rsync, and CI cache restores; content hashes don't.
- **Output fingerprint.** Detects targets modified outside the build.

The database is saved as the build goes, not only at the end: at once
after a `[once]` task, and within a second of a file rule completing.
A build that fails, or a cv process that is killed, keeps the record of
every rule that had finished. The file is replaced by rename, so it is
never left half-written.

### Performance

Content hashing uses an `(path, mtime, size) → hash` cache. Only
re-reads files whose metadata changed. Nearly as fast as `stat()`.

### Non-file artifacts

Annotation for custom fingerprinting:

```
app.img [fingerprint: docker inspect --format '{{.Id}}' myapp]: build/app Dockerfile
    docker build -t myapp .

db/schema [fingerprint: ./schema-version]:
    migrate up
```

The fingerprint command outputs a stable string. If it changes since
last build, the target is stale.

---

## 8. Conditionals

```
if $cc == gcc
    cflags += -Wextra
elif $cc == clang
    cflags += -Weverything
else
    cflags += -Wall
end
```

Comparisons: `==`, `!=`. Operands are expanded before comparison.
Conditionals can appear at file scope or inside other conditionals.

---

## 9. Functions

### Syntax

cv functions use `$[func args]`. This is distinct from shell
`$(...)` and variable `${name}` — each sigil has exactly one meaning:

```
obj = $[patsubst %.cc,$builddir/%.o,$lib_srcs]
src = $[wildcard src/*.c]
lazy version = $[shell git describe]
```

### Built-in functions

| Function | Description |
|----------|-------------|
| `$[wildcard pattern]` | Glob file paths |
| `$[shell command]` | Run a shell command, capture stdout |
| `$[patsubst pat,repl,text]` | Pattern substitution across words |
| `$[subst from,to,text]` | Simple string substitution |
| `$[filter pattern,text]` | Keep words matching pattern |
| `$[filter-out pattern,text]` | Remove words matching pattern |
| `$[dir paths]` | Directory part of each path |
| `$[notdir paths]` | Filename part of each path |
| `$[basename paths]` | Strip suffix from each path |
| `$[suffix paths]` | Extract suffix from each path |
| `$[addprefix prefix,list]` | Prepend to each word |
| `$[addsuffix suffix,list]` | Append to each word |
| `$[sort list]` | Sort and deduplicate |
| `$[word n,list]` | Nth word (1-indexed) |
| `$[words list]` | Word count |
| `$[strip text]` | Normalize whitespace |
| `$[if cond,then,else]` | Conditional expansion |
| `$[findstring needle,haystack]` | Search for substring |

### User-defined functions

```
fn objpath(src):
    return $[patsubst src/%.c,build/%.o,$src]
```

Invoked as `$[objpath $src]`. Named parameters, no positional
`$(1)`/`$(2)`.

### Loops

For generating rules across a matrix:

```
configs = debug release

for config in $configs:
    cflags_$config = $cflags ${cflags_extra_$config}
end
```

---

## 10. Includes

```
include std/c.cv              # opt-in standard rules
include lib/cvfile as lib     # scoped: lib.obj, lib.cflags, etc.
include common.cv             # unscoped paste
include {path}/cvfile as {path}   # auto-discover subdirectory cvfiles
```

### Unscoped includes

`include common.cv` pastes the file's contents into the current
scope. Variables and rules merge directly — same as C `#include`.

### Scoped includes

`include lib/cvfile as lib` includes the file with isolation:

- **Variable scoping.** The child's assignments live under the alias
  prefix. The child's `src = foo.c bar.c` becomes `lib.src` from
  the parent's perspective. The child inherits the parent's
  variables as defaults (`$cc`, `$cflags`) but its own assignments
  do not leak back.

- **Path rebasing.** Targets and prerequisites declared in the child
  are rebased relative to the child's directory. The child writes
  `build/libfoo.a`; cv inserts `lib/build/libfoo.a` into the
  global graph. Cross-references between siblings use relative
  paths: `../lib/build/libfoo.a` from `app/cvfile` resolves to
  `lib/build/libfoo.a` in the global graph.

- **Single graph.** All scoped includes merge into one dependency
  DAG. There is no subprocess boundary, no opaque `$(MAKE)` call.
  cv sees every target and every dependency across the entire
  project, enabling correct incremental builds, parallel execution
  across directory boundaries, and accurate `--why` diagnostics.

### Pattern discovery

```
include {path}/cvfile as {path}
```

The `{path}` capture globs across directories. Each matching
`cvfile` is included with its directory as the scope name. This
is the primary mechanism for multi-directory projects:

```
# root cvfile
cc = clang
cflags = -Wall -O2

include {path}/cvfile as {path}

build/app: lib/build/libfoo.a app/build/main.o
    $cc -o $target $inputs
```

```
# lib/cvfile — sees $cc from parent
src = foo.c bar.c
obj = $[patsubst %.c,build/%.o,$src]

build/libfoo.a: $obj
    ar rcs $target $inputs

build/{name}.o: {name}.c
    $cc $cflags -c $input -o $target
```

After inclusion, the global graph contains targets
`lib/build/libfoo.a`, `lib/build/foo.o`, `lib/build/bar.o`, etc.
The root cvfile references them by their rebased file paths. The
variable `$lib.src` is `foo.c bar.c`.

### Standard library

The standard library (`std/`) provides conventional rules for common
languages:
- `std/c.cv` — C compilation (`cc`, `cflags`, pattern rules)
- `std/cxx.cv` — C++ compilation
- `std/go.cv` — Go build

These are opt-in. cv has no implicit rules and no built-in variables.

Standard library files are embedded in the cv binary — `include std/c.cv`
works without any installation step. A local `std/c.cv` file takes
priority over the embedded version. All variables use `?=` so they can be
overridden before the include.

---

## 11. Discovered dependencies

Some prerequisites are unknown until a recipe runs. A C compile reads
headers no cvfile declared; a codegen step may emit files no cvfile
listed. Make papers over this with `-MMD` plus `-include *.d` plus `-MP`
empty-rule hacks. cv gives discovery a first-class place in the model.

### Hard and soft edges

Every dependency edge is one of two kinds.

| Edge | Source | Constrains | Required to exist? |
|---|---|---|---|
| **Hard** | Declared in the cvfile (`a: b`) | Ordering **and** staleness | Yes — it is an ordering constraint |
| **Soft** | Discovered by running the recipe | Staleness only | No — absence is just "changed" |

A hard edge promises build *order*: `b` is built before `a`'s recipe
runs. A soft edge cannot constrain order — you do not learn it until
*after* the recipe has run — so it can only invalidate.

### Authoring rule

> **Declare in-graph targets. Discover leaves.**

An edge must be hard iff the path is an *in-graph target* — some rule
can produce it. Everything else is safe to discover.

The criterion is **structural**, not based on provenance. Whether a file
is committed, and whether it was once emitted by some out-of-band
generator, are both irrelevant. Committed generated artefacts (vendored
protobuf output, checked-in parsers, lockfiles) are common and
legitimate; committedness tells you nothing about whether *this* build
produces the file.

Because cv knows its own target set, this rule is enforced: a discovered
read whose path matches a known target or pattern that was not declared
as a prerequisite is reported (or auto-promoted to a hard edge, per
policy). It is a latent ordering race.

### Staleness contract

Two rules make the model airtight and fix Make's deleted-file failure:

1. **A recorded soft-dep that has vanished counts as "changed," never as
   "missing input."** Deleting a header that no source still references
   means the recorded input set no longer matches reality → the target
   is stale → rebuild. The rebuild records a fresh read-set that omits
   the deleted file; the stale edge is gone. The edge *triggers the very
   rebuild that erases it* — no `-MP`, no empty phony rules, no `.d`
   files in the tree.

2. **Replace the discovered set wholesale on each successful run — never
   union.** Unioning lets stale edges accumulate. Wholesale replacement
   guarantees the recorded set always reflects the *last actual*
   execution.

Deleting a header while *leaving* an `#include` of it produces a real
compiler error, which cv surfaces — it always defers to the recipe's
exit status rather than pre-judging from a stale edge.

### Mechanisms

Discovery is one capability with three producers.

**Depfile adapter.** The recipe emits a dependency list as a byproduct;
cv parses it, normalizes paths, folds it into the build database, and
discards the file:

```
build/{name}.o [deps: gcc]: src/{name}.c
    $cc $cflags -MMD -MF $depfile -c $input -o $target
```

`[deps: <format>]` names a parser; `$depfile` is a path cv allocates
under `.cv/deps/` (partitioned by config, mirroring the target path).
Formats: `gcc`/`makefile`, `msvc`, `json`, `lines`. This is strictly
better than `-include`: cv owns the parse, folds into the content-hashed
DB, and no `.d` enters the source tree. `std/c.cv` and `std/cxx.cv`
carry this annotation, so `include std/c.cv` gets correct header
tracking with no ritual visible.

**Trace.** Observe the recipe's actual file accesses with zero tool
cooperation:

```
build/{name}.o [deps: trace]: src/{name}.c
    $cc $cflags -c $input -o $target
```

cv runs the recipe under observation and records every path opened
for read. Works for any tool — protoc, sass, bundlers — not just
compilers. Platform-specific and slower than a depfile, so it is
opt-in. Trace also powers verification (below). As shipped, trace runs
on Linux only, under `strace`; macOS tracing (a sandbox profile or
`fs_usage`) is not implemented, and `[deps: trace]` there is an error.

**Scan nodes.** Soft edges cannot inform *this* build's schedule —
except via a cheap pre-pass. A scan node is a separate lightweight
recipe whose output *is* the dependency set, scheduled before the heavy
recipe:

```
build/{name}.o [scan: cc -M $cflags $input]: src/{name}.c
    $cc $cflags -c $input -o $target
```

The scan runs as part of its rule, after the staleness check: an
up-to-date rule is not scanned, and `-n` never scans. The rule's
discovered prerequisites from its last run, generated headers included,
are built before that check, so a changed generator still reaches the
rule. When the rule is stale, the scan runs and any in-graph paths it
finds are built before the heavy recipe, which forces the correct
interleaving. "Two-phase" *emerges* wherever a scan exists rather than
being a second execution mode. The scan's result is recorded with what it
read (the rule's prerequisites and the paths it found): a rule that is
stale for another reason, a changed recipe say, reuses it while its
command and those inputs are unchanged.

### Record-and-reuse is the spine

Two-phase analysis-then-execution is the right capability but the wrong
default. **The previous build's recorded soft-edges *are* the analysis
pass.** On an incremental build, last run's discovered set is an
exact-as-of-last-build approximation of the dependency shape; cv
schedules against it, executes, and re-records. This is safe even when
the shape has drifted, because correctness comes from the post-hoc
content-hash check plus wholesale re-record, never from the schedule.
Scheduling on a stale recorded edge can produce a slightly suboptimal
parallel schedule that self-corrects next run; it can never miss a
rebuild.

So execute-and-record is the default; scan nodes are an opt-in
optimization for large graphs and remote execution, where an action's
inputs must be known before it ships off-machine.

### Build database

The build database (§7) gains, per target+config:

- **Discovered input set** — soft edges from the last successful run,
  with content fingerprints at that time.
- **Discovered output set** — for dynamic outputs (below).

Staleness becomes: declared set changed, discovered set changed
(including a vanished member), any input fingerprint changed, recipe
text changed, or an output fingerprint changed. Everything is
partitioned by config exactly as the existing database is.

### Dynamic outputs

Symmetric to dynamic inputs — a recipe may produce a set of outputs not
known statically:

```
gen/ [writes: manifest gen/.manifest]: schema.idl
    idlc --emit-manifest gen/.manifest schema.idl
```

`[writes: manifest <path>]` reads a producer-emitted list of outputs;
`[writes: trace]` observes them. cv records the discovered output set
and fingerprints each, so downstream consumers and `cv clean` see the
real artefacts.

### Verification

Under trace, cv knows the complete read/write set, so it can assert the
build is correctly specified — something Make cannot do at all. Run
with `--verify` and cv flags:

- **Undeclared reads of an in-graph target** — a recipe read a path
  this build also produces but did not declare. A latent ordering race.
- **Undeclared writes** — output outside the declared/discovered output
  set; graph pollution.
- **Reads outside a declared envelope** — see below.

A recipe may bound its dynamism without enumerating it:

```
build/{name}.o [reads: include/** src/**]: src/{name}.c
    …
```

`[reads: <glob>…]` is a static bound on what the recipe may read. The
verifier checks the recorded reads against it after the run; a remote
scheduler could pre-stage it. Optional. (No sandbox enforces it while
the recipe runs.)

### Syntax summary

| Annotation | Meaning |
|---|---|
| `[deps: gcc\|makefile\|msvc\|json\|lines]` | Recipe emits a depfile at `$depfile`; folded post-run |
| `[deps: trace]` | cv observes the recipe's read-set |
| `[scan: <cmd>]` | Cheap pre-pass run when the rule is stale, producing schedulable edges before the recipe |
| `[scan-format: <fmt>]` | Format of `[scan]` output (default `gcc`) |
| `[writes: manifest <path>]` | Recipe emits a list of its outputs |
| `[writes: trace]` | cv observes the recipe's write-set |
| `[reads: <glob>…]` | Declared read envelope (static bound) |

Any other bracketed annotation is a parse error, so a misspelt or
unimplemented one never becomes a target name. Per-target `[verify]`
is not implemented: use the `--verify` flag.

New recipe variable: `$depfile` — path cv allocates under `.cv/deps/`
for this target's depfile, set only when the rule has a `[deps: …]`
annotation. Sits alongside `$target`, `$input`, `$inputs`, `$stem`,
and `$changed`.

See [`docs/discovered-dependencies.md`](docs/discovered-dependencies.md)
for the full rationale, prior art, and non-goals.

---

## 12. Parallel execution

```
$ cv -j8 test
$ cv -j0 test          # no limit (the default, -j -1, is the number of CPUs)
```

cv builds independent targets concurrently. The dependency graph
determines ordering; siblings in the DAG run in parallel.

Parallel execution respects rule boundaries — a recipe is atomic.
Two recipes never interleave their output. Stdout and stderr from
each recipe are buffered and printed together on completion.

### Pools

```
!device-test [pool: lab]: build/app.apk
    ./run-on-device $input
```

`-j` bounds one cv process. Some resources are shared by every cv process
on the machine: a device lab, a licence seat, a database, a port. A rule
names such a resource with `[pool: <name>]`, and cv holds one of that
pool's slots for as long as the recipe runs. Two rules in the same pool
never exceed the pool's size, whether they are in one run, in two
terminals, or in unrelated detached jobs (§13).

Pool sizes are a property of the machine, not of a project, so they live
in one file, `~/.config/cv/pools.yaml`: a flat mapping of name to size.

```yaml
lab: 1      # physical devices
unity: 2
```

A pool the file does not mention has size 1. A cvfile can therefore name
a resource without every machine being configured first, and the
unconfigured case is the safe one.

**Implicit pool (🎯T37).** `~/.config/cv/admission.yaml` (a separate file,
because an older cv reads every key of `pools.yaml` as a pool) may hold
`implicit_pool: <pool>`. A detached ad-hoc job whose command names no
`-pool` then takes that pool through the ordinary pooled path, unless the
job was started from inside another job. Nesting is read from the
`CV_JOB_ID` the job's supervisor inherited from its submitter, recorded in
`EnterJob` before it overwrites the variable with the job's own id; it
needs no live parent. A parent holding a slot while it waits for a child
asking for the same pool could otherwise wait for ever. Cvfile jobs take
none (their pools are per rule), and the file is read for each job, so
removing the line switches the next job back to unpooled. The only value
accepted is `default`; anything else is off, with a warning in the job's
log. Replace the file atomically (write, then rename over it), because a
job reads it at any moment. A job runs with the config home of the
environment it was submitted from, so one submitted with a different `HOME`,
`XDG_CONFIG_HOME` or `CV_CONFIG_HOME` reads another file and is unlimited.

*An implicit holder's tree uses the slot it has.* A command this feature
admitted to `default` runs cv work that asks for `default` (a rule with
`[pool: default]`, a foreground `cv -pool default`) under the slot it holds
rather than queueing for another: six such wrappers would otherwise fill the
pool with holders waiting for waiters. The holder passes its slot down as
`CV_HELD_LEASES=default=<token>` (replacing whatever it inherited; a job
supervisor drops it), and a foreground process that finds a token naming a
live holding lease in `default` runs under it. Nothing else is reused: an
explicit `-pool`, any other pool, a cvfile job's rules and a detached child
all behave as on master, and with the setting off nothing is reused. A
detached child of an implicit holder takes no slot (it is nested, so exempt)
and shares none.

*What that leaves.* A cycle through work that was not recognised can wait
until someone clears it: a child that scrubbed its environment (so it is not
nested, and takes its own implicit slot), or a nested detached child whose
own command needs a `default` rule (it is exempt, holds nothing, and so
queues for one). cv never fails, cancels or reorders a job for it. While the
setting is on, `cv -pools`, `cv -status`, `cv -status ID` and the MCP job
view say when a pool *may* be deadlocked: every slot is held by a command
whose own process group also contains a waiter for the pool (a foreground cv
in that group, or a job whose submitting `cv -d` ran there, recorded as
`CV_SUBMIT_PGID`), and those waiters have waited a minute
(`CV_DEADLOCK_AFTER`). The message names the holders and waiters. It can be a
false alarm (a holder that submitted work and carried on matches), and it
cannot see a waiter the process groups do not connect to a holder. An
ordinary busy pool is not flagged.

While the setting is on, `cv -d -wait` and `cv -wait ID` print one line on
stderr when a job this feature put in `default` is found queued
(`job N is waiting for a slot in pool default (6 of
6 in use); cv -wait N to keep waiting`), so a caller with a shorter timeout
knows the job is alive. `cv -pools` shows how long each holder has held its
slot.

A slot is a lease: a row in the machine's ledger, a SQLite database at
`~/.local/state/cv/ledger.db`. A lease is valid for 30 seconds. The cv
process that holds one renews it while its recipe runs: it starts trying
10 seconds after each renewal, and retries a busy database with random
pauses under a doubling ceiling, never past the expiry. A lease whose
expiry has passed has lapsed, and other processes count its slot as
free. So there is still no daemon and nothing to clean up: a cv process
that dies stops renewing, and its slot is free within 30 seconds.

A holder that comes back after its expiry (a heavily loaded machine can
stall a live process for that long) reclaims its slot if nobody has used
the gap: its row has not been ended and the pool, counted without it,
still has room. The check and the renewal are one write transaction, so
a reclaim never takes a slot that someone else holds. Once another
process has acted on the lapse (a new holder on an exclusive pool ended
the row, or the pool filled up), the lapse is final.

Taking a slot is one write transaction, and SQLite runs those one at a
time, so two processes cannot both take the last slot. Expiry is measured
on the clock that stops while the machine sleeps, so closing the lid
lapses nothing. A reboot lapses everything.

A recipe waiting for a slot says so (`cv: "device-test" is waiting for
pool "lab"`) and does not occupy a `-j` slot while it waits. It holds a
lease of its own as a waiter, so a waiter that dies stops blocking the
queue. Waiters are admitted highest `--priority` first, and in order of
arrival among equals. A waiter gains one level of priority for each
minute it waits, so low-priority work is not held out for ever.

Rows are never deleted. A lease that ends is marked `released` or
`lapsed`, and the table is the history of what held each pool, and when.
The schema itself refuses a delete, and any change to an ended lease.

A cv process that loses a lease it holds, because it was stopped for
longer than a lease lasts and could not reclaim it, stops its recipe's
process group at once and fails the rule. Each pool recipe runs in its own process group with a
random UUID embedded in its shell command line and environment. When a
new holder takes over a lapsed lease on an exclusive pool (size 1), it
first terminates the stalled predecessor's process group only after
verifying that a live process in that group still carries the lease's
UUID, so a reused PID is never signalled.

The pool is not part of a rule's identity: changing or removing the
annotation does not make its target stale.

### Machine capacity

```
!bench [needs: mem=8G cpu=4]: build/app
    ./bench $input
```

`[needs: <spec>]` declares free machine resources required before a
recipe starts (`mem=<size>`, `cpu=<cores|pct%>`, `disk=<size>`). A need
larger than the machine is rejected when it is parsed. Waiters
queue on the ledger's `sys:capacity` pool in `--priority` (plus aging)
order and check live free capacity from `loadmon`
(`GET http://127.0.0.1:18746/v1/pressure`, overridable via
`CV_LOADMON_URL`). `sys:capacity` is not a size-1 lock: admission is
serial, and concurrency after that is bounded by the cpu and mem claims.
A later waiter that fits may pass a head that does not, until the
head has waited ten minutes. Then cv stops admitting later jobs for
at most 20 minutes and 30 seconds, enough for a 20-minute job to
finish and its load to clear the monitor. After the first observation
of zero holders, this drain ends within 30 seconds even if outside
load still blocks the head. The cycle repeats with ten minutes of
backfill. A head with unknown needs gets the same bounded protection.
A holder's claim counts for three
minutes (`CV_CAPACITY_CLAIM_TTL` overrides this), then the reading is
trusted. A reading older than 30 seconds is stale. A missing or null sample age is
no reading. Without a fresh reading the job waits, and `cv -status` says
`waiting for capacity reading`. If loadmon stays down, cv falls back to
its own CPU-utilisation measurement rather than admitting the work
unchecked, and does not preempt holders on that fallback reading. A
recipe or test timeout is wall clock, so time spent starved after the
step has started counts against it; a failed job whose run sampled CPU
utilisation at or above 90% records `starved` when that load came from
other work, not when the job itself saturated the machine. `cv -status`
names the binary each capacity waiter is running, and the version
that waiter started with. For ad-hoc commands,
`--needs` provides the same gate.

### Preemption

```
!bench [needs: cpu=4] [preempt: pause]: build/app
    ./bench $input

!rebuild [pool: unity] [preempt: kill]: src/main.cs
    ./build-unity
```

`[preempt: kill | pause | never]` declares whether higher-priority work
may preempt a running recipe (default `never`).

- `kill`: when a higher-priority waiter arrives at the head of a full
  pool or short capacity queue, it tags a lower-priority preemptible
  holder's row. The holder stops its UUID-verified recipe process group,
  marks its lease `revoked`, leaves the node unrecorded in `.cv/`, and
  re-queues only that node.
- `pause`: offered only when CPU is the short resource. The holder
  `SIGSTOP`s its UUID-verified recipe process group (keeping its pool
  slot and memory) and `SIGCONT`s it once no higher-priority CPU waiter
  remains queued.

Ready-to-install service files for `cv --daemon` live in
`deploy/com.marcelocantos.cvd.plist` (macOS LaunchAgent with
`AbandonProcessGroup=true`) and `deploy/cvd.service` (Linux systemd user
unit with `KillMode=process`).

### Human gates

A step of a plan can need a person: an approval, or something only a
person can do. The plan is the cvfile, so a gate is an annotation on the
rule that is that step:

```
!deploy [gate: "Ship build $version to the store?"]: build
    ./upload build

!use-mail [gate: "Grant cv Full Disk Access in System Settings"] [until: test -r "$$HOME/Library/Mail"]: deploy
    ./index-mail

!approve-notes [once] [gate: "Are the release notes right?"]: NOTES.md
```

When a gated rule is ready (its prerequisites built, and it is stale),
cv opens a gate instead of running the recipe, before it asks for any
pool slot or capacity. The gate resolves one of three ways:

- **Detected.** `[until: <check>]` is a command cv runs every two
  seconds (and once before opening the gate at all). When it succeeds,
  the work was done and the gate passes with no answer. Prefer this
  whenever completion is observable: a file appears, a port listens, a
  process proceeds, a permission is granted.
- **Answered.** The user answers proceed or stop. Approving something
  and reporting "I've done it" are the same answer, proceed.
- **Timed out**, after `[gate-timeout: <duration>]` (default 24h). A
  timeout counts as stop.

Proceed runs the recipe; a gated rule without one is a checkpoint. Stop
fails the rule, so its dependents do not run and the build fails. The
gate's opening and resolution go into the build's output (a detached
job's log), and `-n` shows gated rules without opening them. A rule that
is up to date does not gate: a `[once]` checkpoint passed for the same
inputs, or a file rule already built, is not asked again, which is also
how a resumed job skips gates it already passed.

**Only the user answers.** That is a rule, not a lock. Agents on this
machine are trusted, if sometimes over-eager to finish, so the rule is
stated where they meet it: on every gate's buttons ("Only the user may
answer this gate. Agents must not press it, call it, or write its
answer."), in the job log, and in `cv -help-agent`. Every answer records
where it came from (`page` or `notification`) in the gate's record and
the job's log, so an answer an agent gave would show. The answer
endpoint, `POST /gates/<id>/answer`, takes the page's form and the
helper's JSON, and refuses a request a browser sent for a page on
another site (its `Origin` or `Sec-Fetch-Site`), so no website can
answer through the user's browser.

When a gate opens, cv asks the helper app `CV Gate.app` (`gate/macos`,
built and installed by `cv gate-app`), by the URL
`cvgate://notify?gate=<id>`, to post a notification under its own
signed identity: a command-line program cannot post one with buttons or
a click action. The notification's Proceed and Stop answer the gate;
clicking it opens `/jobs/<id>#gate-<rule>`, which scrolls to the gate
and highlights it. A gate is a record in `~/.local/state/cv/gates`; one
whose cv has stopped renewing it (every 5 seconds) shows as abandoned.

Pages: a job page shows the job's gates, a banner on every page counts
the gates waiting, and `/gates` lists them all. A job lists its gated
rules as pending steps from the start, from the rule graph.

Ad-hoc `-- cmd` jobs have no plan, so no gates; a job that needs one
uses a cvfile. Off macOS there are no notifications; a gate is answered
on its page.

---

## 13. Command-line interface

```
cv [flags] [target...] [var=value...]
```

| Flag | Meaning |
|------|---------|
| `-f FILE` | Read FILE instead of `cvfile` |
| `-j N` | Parallel jobs (-1, the default, = number of CPUs; 0 = no limit) |
| `-v` | Verbose — print recipe commands |
| `-n` | Dry run — print what would be built |
| `-B` | Unconditional rebuild (ignore build database) |
| `--priority N` | Standing in pool queues: higher is admitted first (default 0) |

Targets and variable assignments can be intermixed:

```
$ cv -j0 cc=clang test:asan
```

If no target is specified, cv builds the first non-task rule.

### Diagnostic flags

| Flag | Meaning |
|------|---------|
| `--why` | Explain why each target is stale |
| `--graph` | Print the dependency subgraph |
| `--state` | Show build database entries |

### Detached jobs

```
$ cv -d test            # prints a job id and returns
3
$ cv --wait 3           # exits with the job's exit status
```

`-d` / `--detach` runs the same command as a job that belongs to no shell
or agent session, so it survives the death of whatever started it. cv
stays a command-line tool: there is no daemon. The job is a second cv
process, started in its own session, and one directory per job under
`~/.local/state/cv/jobs/` holds everything known about it.

| Flag | Meaning |
|------|---------|
| `-d`, `--detach` | Start the run as a job; print its id |
| `--pool NAME` | Hold a slot in pool `NAME` for an ad-hoc command after `--` |
| `--webhook URL` | POST a JSON notice to `URL` when the job ends (or `CV_WEBHOOK_URL`) |
| `--webhook-token TOK` | Optional bearer token for `--webhook` (prefer `CV_WEBHOOK_TOKEN`) |
| `--no-notify` | Disable automatic end-of-job notifications |
| `--status` | List jobs, their states, and active pool leases |
| `--pools` | Show configured and active pools, live holders, and queued waiters |
| `--json` | Format `--status` or `--pools` output as JSON |
| `--log ID` | Print the job's output so far |
| `--follow ID` | Print the job's output until the job ends |
| `--wait ID` | Wait for the job and exit with its status. Reporting the result collects the original T3 thread's pending notice when run in that thread. |
| `-d -wait` | Start the job, print its id, and block until it ends; no T3 notice unless this cv stops waiting first |
| `--cancel ID` | Stop the job and its recipes |
| `--resume [ID...]` | Restart the given jobs, or every interrupted job |
| `--clean-jobs` | Delete the records of jobs that are not running |
| `--redact-jobs` | Take secret environment values out of job records written before cv withheld them |
| `--watch-jobs` | Print where every detached job stands as a line of JSON, again whenever that changes, until stopped. Read-only: it sends no notice and starts no job. `cv-jobfacts` publishes it (docs/design/job-facts.md) |
| `--daemon` | Run the thin restart-safe daemon on `cvd.sock` |
| `--resume-on-start` | With `--daemon`, automatically resume interrupted jobs on startup (default true) |
| `-observe` | One notice-observer pass (`-observe-dry-run`, `-observe-grace`, `-observe-follow`) |
| `-mcp ADDR` | Serve the read-only MCP interface at `http://ADDR/mcp` (loopback only); with `--daemon`, alongside it |

**Ad-hoc commands (`-- <cmd>`).** Passing `--` followed by a command runs
that command directly without requiring a `cvfile`. Combine with `--pool`,
`--priority`, `-d`, and `--webhook` to queue plain commands alongside
project builds in the same machine-wide pools.

**Optional thin daemon (`cv --daemon`).** When `cv --daemon` is running
(listening on `~/.local/state/cv/cvd.sock`), `cv -d` submits jobs over the
socket so they launch inside the daemon's own LaunchAgent / systemd unit,
completely detached from caller threads and cgroups. Like iTerm2's session
restoration, control and execution are split: every worker still runs in
its own session (`Setsid: true`), holds its own SQLite lease in
`ledger.db`, and writes straight to its own log file. Upgrading or
restarting `cv --daemon` (under `AbandonProcessGroup=true` on macOS or
`KillMode=process` on Linux) kills zero running jobs; the replacement
daemon reads `ledger.db` and immediately sees every live worker, while
`cv --wait` falls back transparently to `ledger.db` if the socket drops
mid-wait. Workers spawned during the daemon's lifetime are reaped via
`waitpid` for zero zombies and instant crash/OOM webhook delivery. When no
daemon is running (CI, containers, tests), `cv -d` falls back directly to
local detached execution.

**Read-only MCP interface (`-mcp ADDR`).** For an agent that coordinates
jobs across projects, cv serves two MCP tools over Streamable HTTP at
`http://ADDR/mcp`: `cv_jobs` (which jobs need attention, filtered) and
`cv_job` (one job's state, exit status, launches from the ledger, recovery
links, owning T3 thread and log tail). Both carry what the job says about
itself: its submitter's `-about` text and `-meta` pairs, and the `origin`
cv recorded from the submitting environment (T3 thread, Claude Code
session, Codex thread, or the cv job a recipe submitted it from, which
recipes see as `CV_JOB_ID`). These are the submitter's words, shown as
data. It reads job directories and the
ledger and writes neither: it starts nothing, sends no notice and does not
sweep lapsed leases, so execution and notification keep their own paths.
Responses are built from an allowlist of fields; a job's saved
environment, tokens, notice target and other flags never appear. ADDR must
be loopback, and the SDK refuses non-localhost `Host` headers and
cross-origin browser requests. The daemon serves it when given `-mcp`; if
the address is taken it logs that and runs jobs without it.

**Support route and notice observer.** `cv_support` (MCP) tells an agent in
any repo how to report a cv problem: the resolved cv ledger, the
`bullseye_commit` call that files a target with evidence, and GitHub
Issues. `cv -observe` is a small observer, independent of the notice path
it checks. It compares cv's `job_notify` record with the owning T3
thread's own messages and follow-through. It files missed deliveries and
stranded work through that same route, one open report per kind, keeping
a state file for catch-up and de-duplication.

**Liveness is a lease in the ledger, not a flock or pid.** Each detached
job holds an exclusive 30-second lease in `~/.local/state/cv/ledger.db`
(pool `job:<id>`), claimed before the job process starts and renewed by
the job while it runs. On normal completion or `--cancel`, the job writes
its result and releases its lease immediately, so status and `--wait` see
the outcome without waiting for the lease term. The 30-second expiry
matters only if the supervisor dies without a chance to clean up (crash,
`SIGKILL`, reboot), after which the job appears `interrupted`. A job's
process group carries a random UUID on its command line and environment;
`--cancel` verifies that UUID before signalling the group so a reused PID
is never killed. Recipes do not hold the job's lease, so a stray process
a recipe leaves behind cannot keep a job looking alive.

**End-of-job notifications.** When `--webhook` / `CV_WEBHOOK_URL` is
given, cv POSTs a JSON completion payload (`event`, `job_id`, `state`,
`exit_code`, `dir`, `args`, `attempts`, `created`, `finished`,
`log_path`) with an `Idempotency-Key` header and, if configured,
`Authorization: Bearer <token>`. Webhook flags and env vars are stripped
from the job's arguments and recipe environment, and the token and URL
path are scrubbed from the ledger after delivery. Inside a T3 Code thread
(`T3CODE_THREAD_ID` and `T3CODE_CLI_PATH` set, and no `--webhook`), cv
notifies the thread automatically via `t3 thread send`. Transient errors
retry with jittered backoff and never block or fail the job; if the
supervisor died abruptly, the next cv process to visit the ledger sends
the notice once. A job started with `cv -d -wait` registers its T3 notice
held (`job_notify.held_up_ms`, `held_boot_id`), so not even a job that
ends at once is notified while the cv that started it waits. That cv
renews the hold like a lease, and once it has reported the job's end it
marks the notice collected (`job_notify.collected_by`, its pid) instead
of sending it. A later `cv -wait ID` in that same thread acquires the
hold before waiting, unless delivery has already claimed or sent the
notice. Webhooks and notices for other threads are unaffected.

Overlapping waiters share a lock on the job directory. A waiter that
stops before reporting the result releases the hold only if it is the
last waiter. A killed waiter loses its lock, stops renewing and leaves
the notice for the next sweep after the hold expires. Collection checks
the reported attempt's lease so it cannot silence a resumed job.

**Resuming is re-running.** `--resume` starts the stored command again in
the stored directory and environment. This is correct because of the
build database: a rule that finished is up to date and is skipped (§7
saves the database as rules complete, not only at the end). Steps with
side effects and no output file must be `[once]` tasks (§3) to get the
same treatment; a plain task runs again.

cvd resumes interrupted jobs when it starts (`-resume-on-start`, on by
default). Its LaunchAgent (`deploy/com.marcelocantos.cvd.plist`, with
`RunAtLoad`) and systemd user unit (`deploy/cvd.service`) start it at
login, so a job interrupted by a crash or reboot finishes without anyone
running `cv --resume`. Without cvd, run `cv --resume` by hand.

---

## 14. What's removed

| Make feature | cv stance |
|---|---|
| Tab-only indentation | Any whitespace |
| `$x` as `$(x)` single-char parse | `$name` means `name` |
| `$(func ...)` overloaded for functions and shell | `$[func ...]` for cv functions; `$(...)` is always shell |
| `=` (recursive/lazy by default) | `=` is immediate; `lazy` keyword for deferred |
| `$$` escaping in recipes | Not needed — `$(...)` is shell, `$[...]` is cv |
| Suffix rules (`.c.o:`) | Removed |
| Implicit rules | Removed — use `include std/c.cv` |
| Built-in variables (`CC`, `CFLAGS`) | Removed — use `include std/c.cv` |
| `.PHONY` | `!` prefix |
| `.DELETE_ON_ERROR` | Default behavior |
| `.PRECIOUS` / `.INTERMEDIATE` / `.SECONDARY` | Single `[keep]` annotation |
| `.ONESHELL` | Default behavior |
| `VPATH` / `vpath` | Removed — use explicit paths or scoped includes |
| `$(eval)` | `for` loops + `fn` |
| `define`/`endef` | `fn` |
| `$(call func,$(1),$(2))` | `$[func arg1 arg2]` with named params |
| `$(MAKE)` recursive make | Scoped includes build a single graph — no subprocess boundary |
| Double-colon rules | Removed |
| Archive members `lib(member)` | Removed |
| `-include *.d` / `-MP` ritual | Recipes report what they read; cv records discovered edges in the content-hashed DB (§11). No `.d` files; deleted headers self-heal. |
| `%` (single anonymous stem) | `{name}` (named, multiple) |
| `export` / `unexport` | All variables are environment |
| `override` | Command-line always wins |
| `ifeq ($(X),val)` | `if $X == val` |
| `.RECIPEPREFIX` | Any whitespace |
| `MAKEFLAGS` | `-j` flag, not a variable |

---

## 15. What's kept

| Feature | Notes |
|---|---|
| Dependency DAG execution | Core model unchanged |
| Timestamp-free staleness | Upgraded: content hashing replaces mtime |
| Pattern rules | `{name}` replaces `%`, but same concept |
| Parallel execution (`-j`) | Same |
| `@` / `-` recipe prefixes | Same |
| `$[wildcard]`, `$[shell]`, `$[patsubst]` | `$[...]` syntax, same semantics |
| `include` | Extended with `as` scoping, path rebasing, pattern discovery |
| `-n` dry run | More accurate with build database |
| Command-line variable overrides | Same: `cv cc=clang` |
| Substitution references | `$var:.c=.o` |
| Order-only prerequisites | Same `\|` syntax: `target: prereqs \| order-only` |
| Multi-output rules | Same syntax, explicit grouping semantics |

---

## 16. Example: full project

```
# C++ project with tests, benchmarks, sanitizer support

include std/cxx.cv

# The compiler's own default standard library: libc++ on clang, libstdc++ on g++.
cxx = c++ -std=c++17
cxxflags = -O2 -g -Wall -Wextra
ldflags =
ldlibs =
builddir = build

includes = -Iinclude -Ithird_party

config debug:
    excludes release
    cxxflags += -O0 -DDEBUG

config release:
    excludes debug
    cxxflags += -O2 -DNDEBUG

config asan:
    excludes tsan
    cxxflags += -fsanitize=address,undefined -fno-omit-frame-pointer
    ldflags += -fsanitize=address,undefined

config tsan:
    excludes asan
    cxxflags += -fsanitize=thread
    ldflags += -fsanitize=thread

config dist:
    requires dist
    csp_include = dist
    includes = -Ithird_party

# --- Sources ---

lib_srcs = src/csp.cc src/channel.cc src/runtime.cpp \
           src/reactor.cc src/stack_pool.cc
test_srcs = test/main.cc $[wildcard test/*.test.cc]
bench_srcs = $[wildcard bench/*.bench.cc]

lib_objs = $[patsubst %.cc,%.o,$[patsubst %.cpp,%.o,$lib_srcs]]
test_objs = $[patsubst %.cc,%.o,$test_srcs]
bench_objs = $[patsubst %.cc,%.o,$bench_srcs]

# --- Rules ---

$builddir/src/{name}.o: src/{name}.cc
    $cxx $cxxflags $includes -c $input -o $target

$builddir/src/{name}.o: src/{name}.cpp
    $cxx $cxxflags $includes -c $input -o $target

$builddir/test/{name}.o: test/{name}.cc
    $cxx $cxxflags $includes -Itest -c $input -o $target

$builddir/bench/{name}.o: bench/{name}.cc
    $cxx $cxxflags $includes -c $input -o $target

$builddir/csp_tests: $[addprefix $builddir/,$lib_objs] $[addprefix $builddir/,$test_objs]
    $cxx $cxxflags $ldflags -o $target $inputs $ldlibs

$builddir/csp_bench: $[addprefix $builddir/,$lib_objs] $[addprefix $builddir/,$bench_objs]
    $cxx $cxxflags $ldflags -o $target $inputs $ldlibs

# --- Tasks ---

!test: $builddir/csp_tests
    ./$input

!bench: $builddir/csp_bench
    ./$input

!dist:
    python3 scripts/amalgamate.py

!test-dist: test test:dist

!clean:
    rm -rf build build-* dist .cv/
```

```
$ cv                     # build + run tests
$ cv test:asan           # ASan + UBSan
$ cv test:debug+asan     # debug + ASan
$ cv test:dist           # test distribution build
$ cv -j0 bench:release   # release benchmarks, all cores
$ cv clean               # remove everything
$ cv --why build/src/csp.o # explain why it's stale
```
