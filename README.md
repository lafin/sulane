### sulane

> A command line tool that reports the GitHub Actions status of all your repositories (passed or failed), and can restart failed runs, reactivate suspended workflows, and approve or merge pull requests

### How to use

Requires Go 1.26 or later.

```sh
$ go install github.com/lafin/sulane@main
$ sulane -h
Usage of sulane:
  -config string
    	path to config file (default "config.yaml")
  -dry
    	dry run mode
  -verbose
    	verbose mode (default true)
  -watch duration
    	keep running and check again at this interval, at least 1m (default: check once and exit)
```

Use `-dry` to log what would be restarted, reactivated, approved or merged without doing it. A run is restarted only while its workflow is active and at most 30 days after it was created; a run without jobs, as left by an invalid workflow file, is not restarted. Runs are restarted and workflows reactivated only in repositories that are not archived and that the token's user can write to. A search skips your own pull requests, which GitHub does not let you approve. The daily merge merges your own pull request without an approval, and skips it when its branch requires one.

A failed run is restarted up to its third attempt and then left alone. A pull request is approved at most once per head commit, also when that approval was dismissed. An unsubmitted review of yours also blocks the approval. With `-watch`, a write GitHub refused is tried again after an hour.

In a repository with more than 500 recent runs of one kind (push, schedule or manual), runs older than the oldest one read are neither reported nor restarted.

### Run continuously

`sulane -watch 1m` checks every minute until it is stopped. It needs no webhook, open port or admin rights, and responses that did not change do not count against the GitHub rate limit.

- The `workflows` section must name its `repos`.
- `do_merge_one_pr_per_day_if_no_action_today` is ignored. Schedule a separate run without `-watch` late in the day for it.
- Run one process per GitHub account, each with its own config file.

On a Raspberry Pi or another Linux machine with systemd, `sulane@.service` runs `/etc/sulane/<name>.yaml`:

```sh
# on the development machine; use GOARCH=arm GOARM=7 for a 32-bit system
$ CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/sulane-linux .
$ scp bin/sulane-linux sulane@.service pi:

# on the Raspberry Pi
$ sudo install -m 755 sulane-linux /usr/local/bin/sulane
$ sudo install -m 644 sulane@.service /etc/systemd/system/
$ sudo install -d -m 700 /etc/sulane
$ sudoedit /etc/sulane/work.yaml
$ sudo systemctl daemon-reload
$ sudo systemctl enable --now sulane@work
$ journalctl -fu sulane@work
```

### Config file

`github_login` and `github_token` are required, and the token must belong to that login. The `workflows` section and each search run only with `active: true`. Telegram is optional: when both values are set, a message is sent for every pull request approved by a search.

- A classic token needs the `repo` scope, `read:org` to list your organizations, and `workflow` to merge pull requests that change workflow files.
- A fine-grained token needs read and write access to Actions (restart, reactivate) and Pull requests (approve). For the daily merge it also needs write access to Contents, and to Workflows when a pull request changes workflow files, and read access to your Events: without that, activity in private repositories is not seen. It cannot list organizations, so name their repositories in `repos`.

```yaml
github_login: "your-github-login"
github_token: "your-access-token"
telegram_token: "your-telegram-token"
telegram_chat_id: "your-telegram-chat-id" # numeric
# workflows:
#   active: false
#   should_restart_failed: false
#   should_reactivate_suspended_workflows: true
#   last: "30d" # number of days to look back
#   repos: ["owner/repo"] # leave out for every repository you and your organizations own; required with -watch
#   skip_archive: true
#   do_merge_one_pr_per_day_if_no_action_today: false # approves and merges one PR labeled "automated pr"
# searches:
#   - query: "is:open is:pr review-requested:user-name archived:false"
#     active: true
#     # approves when either one matches
#     should_auto_approve_if_reviewed_by: "user-name" # must have approved the current head commit
#     should_auto_approve_if_created_by: "user-name"
```
