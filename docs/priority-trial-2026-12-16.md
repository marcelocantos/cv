# Detached job priority under contention

**Keep the default at 31.** Neither lower priority came close to the
76–127 s range requested for 🎯T40. Both lower runs also failed a test.
The measurements do not establish a consistent improvement in daemon
latency that would justify a change.

## Build results

cv job 4392 ran all four cases in order on a 16-core arm64 Mac running
macOS 27.2.1, with cv v0.26.0 and Go 1.27.4. It exited 1 because two
cases failed. The package column uses Go's reported time for the root
package, the same metric as 🎯T31. Wall time includes building and linking.
Load is the median one-minute load average while the CPU workers ran.

| Run | Go driver / test thread priority | Package (s) | Wall (s) | Load | Result |
|---|---|---:|---:|---:|---|
| Control A | 31 / 31 | 264.393 | 266.699 | 136.41 | Passed |
| Utility | 20 / 20 | 423.767 | 439.184 | 154.59 | Failed, 🎯T44 |
| Middle, instrumented | 31 / 25 | 287.061 | 289.544 | 162.37 | Failed, 🎯T45 |
| Control B | 31 / 31 | 266.928 | 269.281 | 184.77 | Passed |

The control mean was 265.66 s. Utility took 59.5% longer and the middle
run took 8.1% longer. The earlier gate logs show 76.210 s, 117.199 s
and 127.164 s for jobs 1730, 1766 and 1780. Both current controls also
exceeded that range. The test suite has grown since v0.24.0, and the
host ran other workloads throughout. The historical comparison decides
whether to change the default. It cannot isolate the cost of scheduling.

## Daemon responses

Each entry is the 95th percentile in milliseconds for successful HTTP
requests, using the nearest rank. Each round probed all three services
concurrently, about once a second during the added contention.

| Run | Rounds | Loadmon | mnemo | Bullseye | Failed requests |
|---|---:|---:|---:|---:|---|
| Control A | 254 | 29.80 | 7.83 | 14.17 | 5 Loadmon connections refused |
| Utility | 254 | 28.05 | 8.79 | 8.33 | 0 |
| Middle, instrumented | 254 | 31.72 | 9.18 | 8.22 | 0 |
| Control B | 252 | 29.15 | 7.29 | 9.86 | 0 |

Loadmon restarted during control A. Its PID changed from 1886 to 21914
and the install time changed during the run. The five refusals coincide
with that restart. The slowest successful Loadmon request took 87.6 ms,
well below Sentinel's 3 s deadline. The initial starvation incident did
not recur. One observation per candidate and a changing host load limit
any conclusion about the latency differences.

The probes read Loadmon's `/v1/overview?window=3600`, mnemo's `/health`
and Bullseye's `/plugins/t3` manifest over loopback with a 3 s timeout.
The manifest measures HTTP responsiveness only. Sentinel's recorded
tick advanced during each case and reported Loadmon healthy. This
measures tick progress, not Sentinel request latency.

## How to repeat the comparison

1. Use a scratch export of commit `530f638`. Run a detached cvfile
   recipe in the default pool with `GOWORK=off` and the shared Go cache.
   Run `go test -race -count=1 -timeout 3h .` for each control. Use
   `taskpolicy -c utility` before the same command for utility.
2. For the middle case only, use Go's `-overlay` with a scratch copy
   of Go 1.27.4's runtime/cgo/gcc_unix.c. Include pthread.h and
   pthread/qos.h. Call
   `pthread_set_qos_class_self_np(QOS_CLASS_DEFAULT, -10)` at the
   start of `x_cgo_init` and `threadentry`, aborting on error.
   This lowered the test threads to 25. The driver and linker stayed
   at 31. This tests a middle priority on the root test process only.
   On this host `nice -n 6` left Go threads at 31 and `taskpolicy`
   offered no clamp between 20 and 31.
3. Start 32 CPU-bound pthreads at 31 two seconds before each command.
   Stop them at the first sample after 254 s of command time (twice the
   historical upper bound), or earlier if any probe reaches 2.5 s.
   All four cases reached the time limit for added contention. Allow
   each command to finish under the remaining host load. Utility ran
   about 184 s beyond the contention window.
4. Sample the driver, direct children, CPU workers and cvd with
   `proc_pidinfo` using `PROC_PIDLISTTHREADS` and `PROC_PIDTHREADINFO`.
   Record `pth_priority` per thread. During contention the four runs
   yielded 251, 238, 251 and 249 samples of the root test process.
   Every sampled test thread matched the table. cvd stayed at 31.

## Failures to investigate

- 🎯T44 — At 20, `TestCommittedFloorsSurviveWorkingDeletion` logged
  both expected nudges. Temporary directory removal failed because the
  recorder directory still contained a completion message for job 3.
- 🎯T45 — At 25, `TestLosingLeaseStopsRecipeImmediately` timed out
  waiting 15 s for the supervisor to return. The test did not record
  the child's exit time independently. It cannot establish that the
  child held the resource for those 15 s.

These are observations from single runs. Neither establishes priority
as the sole cause. 🎯T40 remains open.
