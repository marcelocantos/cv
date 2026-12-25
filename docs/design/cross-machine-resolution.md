# Does a cvfile give the same graph on macOS and Linux?

🎯T72.2, prototype P2 of [cross-machine.md](cross-machine.md). Measured
2026-12-26 with `scripts/graphdiff`, on the Mac (macOS arm64) and in Linux
arm64 containers.

**Yes, for the same tree: all 703 goals of the 23 cvfiles have the same
nodes and edges on both.** The graph changes for two other reasons, a
snapshot that lacks something the working tree has and a runner that lacks a
tool. Both can change it without any error.

## Method

Each cvfile directly under `~/work/github.com/*/*` was resolved in four
places. None is the owner's employer's. Every goal the cvfile names was
resolved, and its nodes, edges and resolution error compared. No recipe,
scan or fingerprint ran; `$[shell ...]` did, as it does whenever cv reads a
cvfile.

| Place | What it is |
|---|---|
| live | The working tree on the Mac |
| mac | Its snapshot (🎯T72.1), on the Mac |
| linux | The same snapshot in `golang:1.27`, which has `python3`, `git` and `pkg-config` |
| bare | The same snapshot in an image without `python3` or `git` |

Repeat it with `scripts/graphdiff/across.sh TREE...`.

## Result

The last three columns count goals that differ.

| Project | Files | Snapshot | Goals | mac, linux | live, mac | linux, bare |
|---|---|---|---|---|---|---|
| marcelocantos/cv | 160 | 1.9 MB | 12 | 0 | 0 | 0 |
| marcelocantos/galley | 28 | 1.8 MB | 2 | 0 | 0 | 0 |
| marcelocantos/jago | 24432 | 904.5 MB | 47 | 0 (note 1) | 0 | 0 (note 1) |
| marcelocantos/jevons-speech-safe | 3167 | 73.9 MB | 37 | 0 | 0 | 0 |
| marcelocantos/jevons-wife-location | 3164 | 72.2 MB | 38 | 0 | 0 | 0 |
| marcelocantos/keyalive | 2607 | 17.5 MB | 8 | 0 | 0 | 0 |
| marcelocantos/loadmon | 197 | 3.8 MB | 1 | 0 | 0 | 0 |
| marcelocantos/mcpbridge | 299 | 1.6 MB | 3 | 0 | 0 | 0 |
| marcelocantos/signal-sender-wife-location | 23 | 0.4 MB | 2 | 0 | 0 | 0 |
| marcelocantos/signal-sender | 26 | 0.7 MB | 2 | 0 | 0 | 0 |
| marcelocantos/skills | 91 | 0.8 MB | 2 | 0 | 0 | 0 |
| marcelocantos/skills.pre-rewrite-2026-12-16 | 91 | 0.8 MB | 2 | 0 | 0 | 0 |
| marcelocantos/sqldeep | 150 | 17.9 MB | 18 | 0 | 0 | 0 |
| marcelocantos/sqlift | 68 | 3.0 MB | 18 | 0 | 0 | 0 |
| marcelocantos/sqlpipe | 571 | 68.3 MB | 38 | 0 | 2 | 0 |
| marcelocantos/telepathos | 50 | 0.2 MB | 5 | 0 | 0 | 0 |
| marcelocantos/vellum | 494 | 5.3 MB | 16 | 0 | 0 | 0 |
| squz/carbonrally | 22971 | 473.9 MB | 2 | 0 | 0 | 0 |
| squz/esfera2-hygiene-redo | 23158 | 594.0 MB | 7 | 0 | 0 | 0 |
| squz/esfera2 | 22337 | 577.6 MB | 7 | 0 | 0 | 0 |
| squz/yourworld2-iap | 23103 | 646.2 MB | 146 | 0 | 93 | 41 |
| squz/yourworld2-playlisting | 569 | 182.8 MB | 145 | 0 | 36 | 41 |
| squz/yourworld2 | 23396 | 653.0 MB | 145 | 0 | 93 | 41 |

Note 1: jago's cvfile is refused outright in the containers; see cause 4.
With its `mem=16G` lowered to `8G` in the temporary copy, all 47 goals agree
in all three places.

No cvfile names a node by the tree's absolute path, so node names carry over
between machines.

## Causes

| # | Where | Construct | Effect | Would the needed-node loop fix it? |
|---|---|---|---|---|
| 1 | the three yourworld2 trees, live and mac | `$[shell python3 tools/cv_inputs.py engine]` runs `git -C ge ls-files`. A snapshot has no repository, so the script fails and cv takes the output as empty. | Every edge to the engine's sources disappears, in 40 goals of yourworld2 with no other sign. In yourworld2-playlisting, whose `ge` is not checked out, 31 goals that rightly fail on the Mac resolve in the snapshot. | No. Nothing is missing by name, so nothing is reported as needed. |
| 2 | yourworld2 and yourworld2-iap, live and mac | Inputs that git ignores: `data/id_map.json`, `data/textures/cubemap-selected/manifest.json` | 53 goals fail with `no rule to build`. | No. No rule makes them, so no machine can. They need the `sync` statement of 🎯T72.4. |
| 2 | sqlpipe, live and mac | `build/mutant/sqlpipe.cpp`, left on the Mac by a script and made by no rule | 2 goals fail. They are internal to that script. | No, for the same reason. |
| 3 | the three yourworld2 trees, linux and bare | The same `$[shell python3 ...]` where there is no `python3` | 41 goals lose edges without a word. All 41 also fail for cause 2, so here a build would still stop. | No. As cause 1. |
| 4 | jago, both containers | `[needs: cpu=4 mem=16G]` on one rule. cv checks it against the machine when it reads the cvfile, and the container host has 15.7 GB. | The whole cvfile is refused, every goal with it. | No. The leg never starts. |

sqldeep, sqlift and sqlpipe choose compiler flags with `$[shell uname]`,
`pkg-config` and `/opt/homebrew` tests. Those change recipes and not the
graph, which is why the runner evaluates the cvfile itself.

## What it means for the design

- The needed-node loop would not have helped with any difference found. It
  may still be wanted for `[on:]` nodes; it is not what protects a leg from
  a wrong graph.
- A failed `$[shell ...]` is silent: cv drops both the status and the
  message. That is the real hazard, because a leg would build with inputs
  missing and could report success. cross-machine.md now has the runner
  report its graph for comparison before anything runs.
- `[needs:]` has to be checked where and when the rule runs.
- The yourworld2 trees cannot run on a runner until `cv_inputs.py` stops
  asking git, or the runner has a repository view (🎯T72.15).

## Limits

- A goal that does not resolve is compared only as far as its first missing
  file. In the yourworld2 snapshots that hides the rest of 53 goals.
- Differences inside recipes are not compared.
- linux/amd64, which the Windows PC would run, was not tried.
