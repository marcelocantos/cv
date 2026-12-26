# How cvfile graphs compare across machines

🎯T72.2, prototype P2 of [cross-machine.md](cross-machine.md). Fix-round comparison on 2026-12-26, cv job 10461.

**164 of the 703 Mac goals agreed completely with Linux arm64.** Another 492 had matching observed graphs but incomplete resolution. Linux refused jago's cvfile, which accounts for the remaining 47 goals. The earlier count of 703 included incomplete comparisons and counted jago after changing a capacity requirement in a temporary copy.

## Method

The same 23 project directories were read in four environments. No recipe, scan or fingerprint ran. cvfile expressions such as `$[shell ...]` ran under read-only filesystem access during graph resolution.

| Environment | Tree and tools |
|---|---|
| live | The working tree on macOS arm64 |
| mac | Its snapshot on macOS arm64 |
| linux | The same snapshot in the Linux arm64 `golang:1.27` image with Git, Python and pkg-config |
| bare | The same snapshot in Linux arm64 Alpine without Git or Python |

Graphdiff enumerated each configured graph's expanded targets. It compared nodes and normal, order-only and configuration edges in both directions, and continued past unresolved prerequisites to compare other branches. A required evaluation diagnostic makes its evaluation incomplete even if the two observed graphs match. The diagnostic may affect target discovery, so the comparison treats all goals in the affected resolution conservatively. Explicitly optional probes are reported without preventing agreement.

Run `scripts/graphdiff/across.sh TREE...` to repeat the comparison. Exit 1 means there were differences, incomplete resolutions or a refused cvfile. Tool and input errors preserve their failing status.

## Results

Each comparison cell gives **complete agreement / observed differences / incomplete goals**. The difference and incomplete columns can overlap, as when one side has missing input edges and an evaluation failure. Jago's Linux refusal is counted as 47 missing goals for mac–linux. The linux–bare pair had no jago goals to compare and reported both refusals.

| Project | Mac goals | Live–mac | Mac–linux | Linux–bare |
|---|---:|---:|---:|---:|
| marcelocantos/cv | 12 | 12 / 0 / 0 | 12 / 0 / 0 | 12 / 0 / 0 |
| marcelocantos/galley | 2 | 2 / 0 / 0 | 2 / 0 / 0 | 2 / 0 / 0 |
| marcelocantos/jago | 47 | 47 / 0 / 0 | 0 / 47 / 0 | 0 / 0 / 0 |
| marcelocantos/jevons-speech-safe | 37 | 37 / 0 / 0 | 37 / 0 / 0 | 37 / 0 / 0 |
| marcelocantos/jevons-wife-location | 38 | 38 / 0 / 0 | 38 / 0 / 0 | 38 / 0 / 0 |
| marcelocantos/keyalive | 8 | 8 / 0 / 0 | 8 / 0 / 0 | 8 / 0 / 0 |
| marcelocantos/loadmon | 1 | 1 / 0 / 0 | 1 / 0 / 0 | 1 / 0 / 0 |
| marcelocantos/mcpbridge | 3 | 3 / 0 / 0 | 3 / 0 / 0 | 3 / 0 / 0 |
| marcelocantos/signal-sender-wife-location | 2 | 2 / 0 / 0 | 2 / 0 / 0 | 2 / 0 / 0 |
| marcelocantos/signal-sender | 2 | 2 / 0 / 0 | 2 / 0 / 0 | 2 / 0 / 0 |
| marcelocantos/skills | 2 | 2 / 0 / 0 | 2 / 0 / 0 | 2 / 0 / 0 |
| marcelocantos/skills.pre-rewrite-2026-12-16 | 2 | 2 / 0 / 0 | 2 / 0 / 0 | 2 / 0 / 0 |
| marcelocantos/sqldeep | 18 | 18 / 0 / 0 | 18 / 0 / 0 | 18 / 0 / 0 |
| marcelocantos/sqlift | 18 | 18 / 0 / 0 | 0 / 0 / 18 | 0 / 0 / 18 |
| marcelocantos/sqlpipe | 38 | 36 / 2 / 2 | 0 / 0 / 38 | 0 / 0 / 38 |
| marcelocantos/telepathos | 5 | 5 / 0 / 0 | 5 / 0 / 0 | 5 / 0 / 0 |
| marcelocantos/vellum | 16 | 16 / 0 / 0 | 16 / 0 / 0 | 16 / 0 / 0 |
| squz/carbonrally | 2 | 2 / 0 / 0 | 2 / 0 / 0 | 2 / 0 / 0 |
| squz/esfera2-hygiene-redo | 7 | 7 / 0 / 0 | 7 / 0 / 0 | 7 / 0 / 0 |
| squz/esfera2 | 7 | 7 / 0 / 0 | 7 / 0 / 0 | 7 / 0 / 0 |
| squz/yourworld2-iap | 146 | 0 / 93 / 146 | 0 / 0 / 146 | 0 / 52 / 146 |
| squz/yourworld2-playlisting | 145 | 0 / 91 / 145 | 0 / 0 / 145 | 0 / 52 / 145 |
| squz/yourworld2 | 145 | 0 / 93 / 145 | 0 / 0 / 145 | 0 / 52 / 145 |
| Total | 703 | 265 / 279 / 438 | 164 / 47 / 492 | 164 / 156 / 492 |

## Causes and placement implications

| Where | What happened | Needed-node loop |
|---|---|---|
| yourworld2, yourworld2-iap and yourworld2-playlisting | `cvfile:11` calls `tools/cv_inputs.py engine`, which asks Git for engine inputs. The snapshot has no repository for it to query. Alpine also lacks Python and reports additional failed probes. The Linux–bare pair shows 52 observed differences in each tree. | It cannot request an input whose edge disappeared. A repository view or an explicit input list is required. |
| yourworld2 and yourworld2-iap | The next graph includes missing source inputs `data/id_map.json`, `data/id.21600x10800.u16.bin.gz` and `data/textures/cubemap-selected/manifest.json`. Traversing the other branches exposed missing inputs beyond the first resolution error. | None has a producer. The sync rules in 🎯T72.4 can make the required inputs available. |
| sqlpipe | Two goals lose the generated `build/mutant/sqlpipe.cpp` input in the snapshot. Linux also reports three failed tool probes at cvfile lines 2, 5 and 6. | The needed-node loop cannot provision tools or produce a file with no rule. A deliberate tool probe can use `$[shell? ...]`. |
| sqlift | Linux reports failed shell probes at `cvfile:3` and `std/cxx.cv:4`. The observed graphs match while all 18 goals remain incomplete. | No graph edge can request a missing tool. |
| jago | `[needs: cpu=4 mem=16G]` on a single rule exceeds the containers' 15.7 GB and causes cvfile evaluation to refuse all 47 goals. The fix-round comparison kept the original rule. | Admission must check the rule that is about to run. |

The graph preflight must check typed edges **and** required evaluation diagnostics. Matching empty expansions can hide dependencies on both sides. Separate requirements govern recipe execution, tool availability and files found later by scans. Recipe differences and Linux amd64 were outside this comparison.
