#compdef cv

_cv() {
    local -a targets flags

    flags=(
        '-C[change to directory before doing anything]:dir:_directories'
        '-f[cvfile to read]:file:_files'
        '-v[verbose output]'
        '-B[unconditional rebuild]'
        '-n[dry run]'
        '-j[parallel jobs]:jobs:'
        '--priority[standing in pool queues; higher is admitted first]:priority:'
        '(-d --detach)'{-d,--detach}'[run as a detached job and print its id]'
        '--pool[hold a pool slot for an ad-hoc command after --]:pool:'
        '--needs[machine capacity required for an ad-hoc command after --]:spec:'
        '--webhook[POST JSON completion notice to URL when detached job ends]:url:'
        '--webhook-token[bearer token for --webhook]:token:'
        '--no-notify[disable automatic end-of-job notifications]'
        '--open[open the live page of a detached job in the browser]'
        '--status[list detached jobs]'
        '--pools[show machine-wide pools, live holders, and queued waiters]'
        '--json[format --status or --pools output as JSON]'
        '--log[print a detached job log]:job id:'
        '--follow[print a detached job log until the job ends]:job id:'
        '--wait[wait for a detached job]:job id:'
        '--cancel[stop a detached job]:job id:'
        '--resume[restart interrupted jobs]'
        '--clean-jobs[delete records of jobs that are not running]'
        '--daemon[run the thin restart-safe cv daemon on cvd.sock]'
        '--resume-on-start[with --daemon, automatically resume interrupted jobs on startup]'
        '--why[explain why targets are stale]'
        '--graph[print dependency subgraph]'
        '--state[show build database entries]'
        '--help-agent[print the cv agents guide]'
        '--version[print version and exit]'
    )

    # Get targets and configs from cvfile
    targets=(${(f)"$(cv --complete 2>/dev/null)"})

    _arguments -s $flags '*:target:compadd -a targets'
}

_cv "$@"
