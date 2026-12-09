#!/bin/sh
set -eu

root=$(CDPATH='' cd -- "$(dirname "$0")" && pwd -P)
if [ "${1:-}" != --isolated ]; then
    exec sh "$root/local-checks.sh" --clean-git-env sh "$root/local-checks-test.sh" --isolated
fi
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1
unset CI GITHUB_ACTIONS MAKEFLAGS LOCAL_CHECKS_FRESH

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

git init -q --template= "$tmp/caller"
git init -q --template= "$tmp/repo"
cp "$root/local-checks.sh" "$tmp/repo/"
cd "$tmp/repo"
cat > local-checks.commands.sh <<'SH'
run_checks() {
    [ -z "${GIT_DIR+x}${GIT_WORK_TREE+x}${GIT_INDEX_FILE+x}${GIT_CONFIG_COUNT+x}" ]
    echo run >> .git/calls
    if [ "${CHANGE_TRACKED:-0}" = 1 ]; then
        echo dirty >> tracked
    fi
    return "${CHECK_EXIT:-0}"
}

local_checks_key() {
    printf '%s\n' "${CHECK_PROFILE:-default}"
}
SH
commit() {
    git -c core.hooksPath=/dev/null -c commit.gpgsign=false \
        -c user.name=Fixture -c user.email=fixture@example.test commit -qm "$1" --allow-empty
}
calls() {
    wc -l < .git/calls | tr -d ' '
}
printf '%s\n' base > tracked
git add local-checks.sh local-checks.commands.sh tracked
commit initial

before=$(cksum < "$tmp/caller/.git/config")
GIT_DIR="$tmp/caller/.git" GIT_WORK_TREE="$tmp/caller" \
    GIT_INDEX_FILE="$tmp/caller/.git/index" GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0=core.bare GIT_CONFIG_VALUE_0=true sh local-checks.sh
test "$(cksum < "$tmp/caller/.git/config")" = "$before"
test ! -e "$tmp/caller/.git/index"
test ! -e "$tmp/caller/.git/local-checks-passed"
stamp=.git/local-checks-passed
test "$(head -n 1 "$stamp")" = "$(git rev-parse HEAD)"
sh local-checks.sh
test "$(calls)" = 1

touch untracked
sh local-checks.sh
rm untracked
echo staged >> tracked
git add tracked
sh local-checks.sh
git restore --staged --worktree tracked
sh local-checks.sh
test "$(calls)" = 3

LOCAL_CHECKS_FRESH=1 sh local-checks.sh
CHECK_PROFILE=other sh local-checks.sh
CHECK_PROFILE=other sh local-checks.sh
test "$(calls)" = 5

commit second
old_stamp=$(cat "$stamp")
result=0
CHECK_EXIT=42 sh local-checks.sh || result=$?
test "$result" = 42
test "$(cat "$stamp")" = "$old_stamp"

CHANGE_TRACKED=1 sh local-checks.sh
test "$(cat "$stamp")" = "$old_stamp"
git restore --worktree tracked
CI=true sh local-checks.sh
test "$(cat "$stamp")" = "$old_stamp"
MAKEFLAGS=i sh local-checks.sh
test "$(cat "$stamp")" = "$old_stamp"
sh local-checks.sh
sh local-checks.sh
test "$(calls)" = 10
test "$(head -n 1 "$stamp")" = "$(git rev-parse HEAD)"
printf '%s\n' 'Local checks cache and Git isolation passed.'
