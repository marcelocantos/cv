_cv() {
    local cur="${COMP_WORDS[COMP_CWORD]}"

    # Complete flags
    if [[ "$cur" == -* ]]; then
        COMPREPLY=($(compgen -W "-C -f -v -B -n -j --priority -d --detach -on --on --label --about --meta --baseline --baseline-check --reason --no-cause --note --accept-gap --pool --needs --webhook --webhook-token --no-notify --open --status --pools --json --log --follow --wait --cancel --resume --clean-jobs --redact-jobs --watch-jobs --daemon --resume-on-start --guard-shell --mcp --observe --observe-dry-run --observe-grace --observe-since --observe-follow --why --graph --state --verify --help-agent --version" -- "$cur"))
        return
    fi

    # Complete targets and configs from cvfile
    local targets
    targets=$(cv --complete 2>/dev/null)
    COMPREPLY=($(compgen -W "$targets" -- "$cur"))
}

complete -F _cv cv
