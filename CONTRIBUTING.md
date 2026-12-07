# Contributing to runner-up

Thanks for your interest in contributing!

## Getting Started

```sh
git clone https://github.com/kunchenguid/runner-up.git
cd runner-up
make build
make test
```

## Making Changes

1. Fork the repo and create a branch from `main`.
2. Make your changes.
3. Run `make lint` and `make test` to verify.
4. Open a pull request (see **Contribution Gate** below).

## Contribution Gate

PRs to `main` must be raised through [no-mistakes](https://github.com/kunchenguid/no-mistakes),
and using it is the contributor's responsibility. `main` requires two checks:

- `PR must be raised via no-mistakes` — a hand-opened PR stays red until the branch is
  pushed through the gate. The gate writes a pipeline attestation whose `head_sha`
  matches the PR head; a hand-added marker is not enough.
- `CI passed` — formatting, `go vet`, and `go test ./...` with a build on Linux, macOS,
  and Windows all pass.

### Setup (one-time)

```sh
# Install no-mistakes
curl -fsSL https://raw.githubusercontent.com/kunchenguid/no-mistakes/main/docs/install.sh | sh
no-mistakes doctor   # needs git + a supported agent runner + gh

# no-mistakes opens PRs against your `origin` remote, so origin must point to
# the parent (kunchenguid/runner-up). If you cloned the parent directly you're
# already set; if you cloned your fork instead, reset origin first:
#   git remote set-url origin https://github.com/kunchenguid/runner-up.git
# Then point the gate at your fork via --fork-url. The gate pushes validated
# branches to your fork while opening PRs against the parent (origin).
no-mistakes init --fork-url https://github.com/<you>/runner-up.git
```

### Raising a PR

```sh
# On your feature branch, push through the gate (not git push origin)
git push no-mistakes

# Drive the pipeline to completion
no-mistakes                    # TUI, or:
no-mistakes axi run --intent "<what you set out to accomplish>"
# Loop on gate: with no-mistakes axi respond --action approve|fix|skip
# until outcome: checks-passed
```

The gate pushes your branch to your fork, opens (or updates) the PR against the parent
repo, and writes the attestation into the PR body. Once the pipeline hits
`checks-passed`, the `PR must be raised via no-mistakes` check goes green on its own.

### Workflow file changes

If your PR touches `.github/workflows/*.yml`, the push to your fork requires a git
credential with the `workflow` scope. GitHub rejects the push with
`refusing to allow an OAuth App to create or update workflow ... without workflow scope`
if the stored token lacks it. Fix it before pushing:

```sh
# Add the workflow scope to your gh credentials, then configure git to use it.
# gh auth refresh re-runs the OAuth flow to add the scope. If you authenticate
# with a PAT, its scopes are immutable — create a new PAT that includes the
# workflow scope on GitHub and re-authenticate with gh auth login --with-token.
gh auth refresh -s workflow
gh auth setup-git
```

### Tips

- The attestation's `head_sha` must match the current PR head. If you force-push,
  rebase, or the pipeline auto-fixes land new commits, re-run
  `no-mistakes axi run` (or `no-mistakes rerun`) to produce a fresh attestation —
  do not hand-edit the PR body.
- Let the pipeline make its own fix commits (review/test/lint auto-fixes land on
  the branch). Don't abort-and-restart to fix a finding yourself mid-run; respond
  at the gate instead.

See the [no-mistakes quick start](https://kunchenguid.github.io/no-mistakes/start-here/quick-start/)
for the full walkthrough.

## Guidelines

- Keep PRs focused — one feature or fix per PR.
- Follow existing code style (`gofmt` is enforced in CI).
- Add tests for new functionality when possible.

## Before a release

release-please opens a release PR, and merging it publishes the release. CI
installs no Tart, so the tests against real Tart skip there and report passed
without running. Before merging a release PR, run them on a Mac with Apple
silicon and [Tart](https://tart.run) installed:

```sh
make test-real-tart
```

The check runs tests named `TestRealTart...` in `cmd/` and `internal/agent/`
against private Tart stores. It fails when Tart is missing.
`internal/ciguard` checks that the Make target selects the real-Tart tests.

To include the isolated-network probe, set `RUNNER_UP_TART_TEST_HOME` to the
absolute path of a separate Tart store with no local VMs. Set
`RUNNER_UP_TART_TEST_IMAGE` to a macOS OCI image cached in that store. The probe
starts a stand-in runner, not a GitHub Actions runner. Optionally set
`RUNNER_UP_TART_HOST_IP` to the Mac's fixture IPv4 address and
`RUNNER_UP_TART_PEERS` to space-separated `IPv4:port` pairs for TCP listeners
you control. The probe checks that the host can reach each listener before
and after the guest fails to connect.

## Reporting Issues

Open a [GitHub issue](https://github.com/kunchenguid/runner-up/issues) with steps to reproduce. Include your OS, architecture, and runner-up version (`runner-up version`).

## License

By contributing, you agree that your contributions will be licensed under the [MIT License](LICENSE).
