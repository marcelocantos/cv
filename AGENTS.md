# Waiting for detached jobs

Use `cv -d -wait -label <name> <target>` to start a long job. If the wait
times out, keep waiting with `cv -wait ID` in the original T3 thread. Check
`cv -status -json ID` if the job itself could have exited with code 124.

Both forms hold that thread's pending completion notice while they wait.
Only a wait that reports the job's final status collects the notice,
including when the job fails. A timeout, signal or error before the report
leaves the safety notice available. A wait in another thread leaves the
original thread's notice alone. Webhooks are always sent.
