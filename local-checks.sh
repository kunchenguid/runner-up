#!/bin/sh
set -eu

git_vars=$(git rev-parse --local-env-vars)
for name in $git_vars; do
    unset "$name"
done

if [ "${1:-}" = --clean-git-env ]; then
    shift
    [ "$#" -gt 0 ] || exit 2
    exec "$@"
fi
if [ "$#" -ne 0 ]; then
    printf '%s\n' 'Usage: sh local-checks.sh [--clean-git-env command ...]' >&2
    exit 2
fi

root=$(CDPATH='' cd -- "$(dirname "$0")" && pwd -P)
cd "$root"
git_dir=$(git rev-parse --absolute-git-dir)
[ -z "$(git rev-parse --show-prefix)" ] || exit 2
stamp="$git_dir/local-checks-passed"

. "$root/local-checks.commands.sh"

cache_key() {
    [ "${LOCAL_CHECKS_FRESH:-0}" != 1 ] && [ -z "${CI:-}${GITHUB_ACTIONS:-}" ] || return 1
    flags=${MAKEFLAGS:-}
    case "${flags%% *}" in
        --*) ;;
        *[inqt]*) return 1 ;;
    esac
    changes=$(git --no-optional-locks status --porcelain=v1 --untracked-files=all --ignore-submodules=none) || return 1
    [ -z "$changes" ] || return 1
    head=$(git rev-parse --verify HEAD) || return 1
    printf '%s\n' "$head"
    if command -v local_checks_key >/dev/null 2>&1; then
        local_checks_key || return 1
    fi
}

key=$(cache_key) || key=
if [ -n "$key" ] && [ -r "$stamp" ] && [ "$(cat "$stamp")" = "$key" ]; then
    printf 'Local checks already passed for %s.\n' "$(git rev-parse --verify HEAD)"
    exit 0
fi

(run_checks)

if [ -n "$key" ] && next_key=$(cache_key) && [ "$next_key" = "$key" ]; then
    tmp=$(mktemp "$stamp.XXXXXXXX")
    trap 'rm -f "$tmp"' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM
    printf '%s\n' "$key" > "$tmp"
    mv -f "$tmp" "$stamp"
fi
