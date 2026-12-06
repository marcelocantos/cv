# Adoption trial, 2026-12-06 (🎯T6.9)

Twenty real jobs from the owner's projects, run through the installed
`cv -d` (0.12.0+detach.1a4a17d, signed, under the `cvd` LaunchAgent) on
the shared Mac while other agents were working. Load average reached
326. Each job's `cv -wait` exit status was checked against its state in
`cv -status` and the tail of its log; they agreed for every job.

| Job | Label | Arguments | State | Exit |
|---|---|---|---|---|
| 1 | trial: cv gate (notice on) | `gate` | done | 0 |
| 4 | trial: gouml go test | `-needs cpu=4 -- go test ./... -count=1` | done | 0 |
| 21 | trial2: benchbook go test | `-needs cpu=4 -- go test ./... -count=1` | done | 0 |
| 22 | trial2: fidelity go test | `-pool cv-trial -- go test ./... -count=1` | failed | 1 |
| 23 | trial2: headroom go test | `-needs cpu=4 -- go test ./... -count=1` | done | 0 |
| 24 | trial2: inkline go test | `-pool cv-trial -- go test ./... -count=1` | done | 0 |
| 25 | trial2: jv0 go test | `-needs cpu=4 -- go test ./... -count=1` | done | 0 |
| 26 | trial2: killset go test | `-pool cv-trial -- go test ./... -count=1` | failed | 1 |
| 27 | trial2: membrane go test | `-needs cpu=4 -- go test ./... -count=1` | failed | 1 |
| 28 | trial2: mnemo go test | `-pool cv-trial -- go test ./... -count=1` | failed | 1 |
| 29 | trial2: openwindow go test | `-needs cpu=4 -- go test ./... -count=1` | failed | 1 |
| 30 | trial2: pressgang go test | `-pool cv-trial -- go test ./... -count=1` | done | 0 |
| 31 | trial2: quorum go test | `-needs cpu=4 -- go test ./... -count=1` | done | 0 |
| 32 | trial2: relic go test | `-pool cv-trial -- go test ./... -count=1` | done | 0 |
| 33 | trial2: spyder go test | `-needs cpu=4 -- go test ./... -count=1` | failed | 1 |
| 34 | trial2: t3-open-with go test | `-pool cv-trial -- go test ./... -count=1` | done | 0 |
| 35 | trial2: vendep go test | `-needs cpu=4 -- go test ./... -count=1` | done | 0 |
| 36 | trial2: witness go test | `-pool cv-trial -- go test ./... -count=1` | done | 0 |
| 37 | trial2: xbnf go test | `-needs cpu=4 -- go test ./... -count=1` | done | 0 |
| 38 | trial2: ytt go test | `-pool cv-trial -- go test ./... -count=1` | done | 0 |

Every failure is the project's own. Two were rerun outside cv and fail
the same way there (`membrane/runtime`; `mnemo/internal/compact`
`TestCompactWritesSpansToRealStore` and
`TestWatcherIncrementalScanCatchesThresholdCrossing`). The rest are
10-minute test timeouts (`killset`, `openwindow`) and timing-sensitive
tests (`fidelity` `TestOracle`, `spyder` appchannel and dispatch tests)
under the load described above.

Exercised along the way:

- **Pools.** `cv-trial` (size 3) held 3 and queued the rest in arrival
  order, as `cv -pools` showed throughout.
- **Daemon restart.** `svc restart cvd` 3 s after the second round
  started, with 20 jobs running or queued. All of them carried on and
  ended normally, and the new daemon answered every `cv -wait`.
- **Environment capture.** Round 2 was started with `GOWORK=off` in
  the caller's environment, and the jobs ran with it. Round 1, without
  it, failed at `go test` setup because ~/work/github.com/marcelocantos/go.work
  does not list those modules. That is a correct report of a real
  failure; those round-1 jobs (2, 3, 5–20) are not counted above.
- **T3 notice.** Job 1 ran with notices on and posted
  "cv job 1 done (exit 0)" to the thread that started it.
- **Privacy grant.** macOS asked once for App Management for the
  daemon; the owner granted it. The binary is signed with the Canticode
  Developer ID under `com.marcelocantos.cv` on every install, so the
  grant survives upgrades.

Defects found:

- 🎯T6.11. `-needs cpu=4` admitted 9 jobs at once on a 16-core
  machine, because admission compares each waiter with loadmon's
  current free reading and a freshly admitted job has not loaded the
  machine yet. The doctrine meanwhile bounds load with
  `-pool default` (6), as Pueue's `default` group did.
- Before the trial, while closing 🎯T6.10: a launcher that lost a
  launch race to a job that had just started was told "already
  running" instead of "attempt taken", so `cv -wait` could fail on a
  job another process had just started. Found by
  `TestANeverStartedJobIsLaunchedByExactlyOneOfItsRescuers` (flaky,
  3 of 6), fixed in 1a4a17d before install.
