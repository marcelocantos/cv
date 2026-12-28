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
        '(-on --on)'{-on,--on}'[run a detached portable goal on a named runner]:runner:'
        '--label[with -d, name the job in --status]:name:'
        '--about[with -d, say what the job is for and why]:text:'
        '--baseline[write measurements of the rules into the cvfile baseline]'
        '--baseline-check[fail if the baseline loosens without a logged reason]'
        '--reason[with --baseline, why slower times are accepted]:reason:'
        '--no-cause[answer a floor nudge with --note]:job ID:'
        '--note[what you checked without finding a cause]:note:'
        '--accept-gap[with --baseline and --reason, accept an escalated time]:rule:'
        '*--meta[with -d, attach KEY=VALUE metadata; with --status, filter by it]:key=value:'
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
        '--wait[wait for a detached job; with -d, start the job and wait for it]::job id:'
        '--cancel[stop a detached job]:job id:'
        '--resume[restart interrupted jobs]'
        '--clean-jobs[delete records of jobs that are not running]'
        '--redact-jobs[take secret environment values out of old job records]'
        '--watch-jobs[print every detached job’s state as JSON lines, again at each change]'
        '--daemon[run the thin restart-safe cv daemon on cvd.sock]'
        '--resume-on-start[with --daemon, automatically resume interrupted jobs on startup]'
        '--guard-shell[with --daemon, the guard shell for jobs submitted from inside a sandbox]:path:_files'
        '--mcp[serve the read-only MCP interface at http://ADDR/mcp]:addr:'
        '--observe[run one pass of the notice observer]'
        '--observe-dry-run[with --observe, print findings and file nothing]'
        '--observe-grace[with --observe, how long after a job ends before its notice is judged]:duration:'
        '--observe-since[with --observe, also judge jobs that ended within this long]:duration:'
        '--observe-follow[with --observe, how long a thread has to answer a failure]:duration:'
        '--why[explain why targets are stale]'
        '--graph[print dependency subgraph]'
        '--state[show build database entries]'
        '--verify[error on undeclared reads of in-graph targets]'
        '--help-agent[print the cv agents guide]'
        '--version[print version and exit]'
    )

    # Get targets and configs from cvfile
    targets=(${(f)"$(cv --complete 2>/dev/null)"})

    _arguments -s $flags '*:target:compadd -a targets'
}

_cv "$@"
