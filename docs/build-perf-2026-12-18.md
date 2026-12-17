# What cv waited for during the v0.29.0 release

Job 5589 took 677.7 seconds at commit `fcaac87`. Two sequential GitHub
Actions runs occupied 478 seconds, about 71% of the elapsed time.
The local process tree used 110.9 CPU seconds on a 16-core machine.
That measurement excludes work on GitHub's runners.

## Critical path

The [release rule](../cvfile#L59) requires the local gate before the push,
successful branch checks before tagging, and the release assets before
publishing the Homebrew formula.

| Stage | Elapsed | Evidence |
| --- | ---: | --- |
| Local gate | 152.4 s | Job 5589 recorded the prerequisite separately. |
| [Branch checks](https://github.com/marcelocantos/cv/actions/runs/50180830170) | 238 s | 23:13:05–23:17:03 UTC on 17 December |
| [Tag checks and assets](https://github.com/marcelocantos/cv/actions/runs/50181505098) | 240 s | 23:17:12–23:21:12 UTC on 17 December |
| Homebrew publication | 21.7 s | First and last tapper timestamps in the job log |
| Remaining overhead | 25.6 s | Residual including push, polling, tag creation and handoffs |

The [baseline](../cvfile.baseline.json) assigns **140 seconds** to a fresh
release. The local gate already has a 60-second floor. Each subsequent
workflow runs [the real lease test](../cmd/cv/ledger_test.go#L180) for a
30-second lease plus a 10-second renewal. All six test logs recorded
40.06–40.50 seconds. The platforms run concurrently, so each workflow
adds one 40-second wait. Runner queues, polling and network delays add
no fixed allowance. The three archives and their checksums total
17,062,675 bytes.

## Where time could be saved

1. **Repeated tests, high impact and high risk.** Both workflows test the
   same commit. The tag's slowest test step took 190 seconds. That is an
   upper bound on savings from reusing test results alone. The tag still
   needs versioned builds and uploads. 🎯T49 explicitly requires tag tests.
   🎯T56 tracks the investigation and the need to preserve those checks
   unless the owner changes the requirement.
2. **Polling, low impact.** The release checked branch results at 15-second
   intervals. Only nine seconds elapsed between branch completion and
   creation of the tag run, including tag creation. Shorter polling could
   recover at most part of those nine seconds and would add API calls.

Only the baseline changed. No speedup is claimed. The measurements use
the completed job, workflow timestamps and test logs. Repeating a release
for clean or incremental timing would publish again. Job 5618 instead
verified that cv loaded the committed floor in an isolated repository
with harmless stand-ins for both recipes.
