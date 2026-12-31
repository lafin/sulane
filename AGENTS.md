# sulane

Goal: catch signals from different sources and trigger actions on them.

Go CLI (single `main` package): each run reads `config.yaml`, polls the sources, acts and exits. `-watch 1m` repeats
the same pass in one process, with unchanged responses served from memory (`etag.go`). There is no webhook listener or
stored state. GitHub is the only source today.

| Signal | Action | Code |
|---|---|---|
| Latest run of a workflow on `main`/`master` failed | restart it | `workflow.go`, `service.go` |
| Workflow disabled by GitHub for inactivity | reactivate it | `workflow.go` |
| No GitHub activity by the user today | approve and merge one PR labeled `automated pr` | `repo.go` |
| Open PR matches a configured search and its author or reviewer criterion | approve it, notify Telegram | `pull_request.go`, `telegram.go` |

## Commands

```sh
make test                               # go test -race
make lint                               # all files, CRAP issues fail
make lint CRAP_SCOPE=touched CRAP=warn  # only files changed since merge-base with main
go run . -dry                           # real config and real API reads, no GitHub writes
```

- Lint only through `make lint`. The config needs the `crap` plugin (`.custom-gcl.yml`) and a fresh `coverage.out`;
  the stock `golangci-lint` binary fails on it.
- Never run without `-dry` to try something out: it approves, merges and restarts on real repositories.
- There is no CI. Run `make test` and `make lint` before finishing a change.

## Adding a signal or action

1. Add its options to `Config` in `main.go`, off by default, with defaults in `defaultConfig` and `MergeConfig`.
2. Call it from `processConfig`. Options reach the code as typed context keys (`args.go`).
3. Cover it in `flow_test.go` with `serveGitHub`, a fake API that records writes. Assert the exact writes, including
   none for `-dry` and for every case that must not act.
4. Update the config example in `README.md` and the table above.

## Rules

- Every write honours `keyDry`.
- `-watch` repeats every pass, so an action must not repeat on unchanged data: derive "already done" from GitHub, as the
  run attempt cap and the own review on the head do. An action that cannot do so stays out of `-watch`.
- Fail closed: when the data behind a decision is missing, truncated or stale, skip the action and log why.
- Approvals and merges are pinned to the head SHA that was checked. An approval by a trusted reviewer counts only for
  the current head.
- The daily merge accepts only PRs in the user's own repositories, opened by a bot or by the user. It writes the only
  approval a bot's PR has. GitHub refuses approving your own PR, so that one is merged only when it needs no approval.
- Skip a write GitHub is known to refuse before sending it. `refusal.go` holds back the rest for an hour; it is a
  backstop, not a replacement for such a check.
- One failing repository, search or notification is logged and must not stop the rest.
- Never log a Telegram error directly: it contains the bot token. Use `redactTelegramError`.
- `config.yaml` holds real tokens and is gitignored. Never commit it or print its contents.
- Keep `.golangci.crap-baseline.txt` empty: add tests or split the function instead.
