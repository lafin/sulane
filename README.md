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
```

Use `-dry` to log what would be restarted, reactivated, approved or merged without doing it.

### Config file

`github_login` and `github_token` are required. The `workflows` section and each search run only with `active: true`. Telegram is optional: when both values are set, a message is sent for every pull request approved by a search.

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
#   skip_archive: true
#   do_merge_one_pr_per_day_if_no_action_today: false # approves and merges one PR labeled "automated pr"
# searches:
#   - query: "is:open is:pr review-requested:user-name archived:false"
#     active: true
#     # approves when either one matches
#     should_auto_approve_if_reviewed_by: "user-name" # must have approved the current head commit
#     should_auto_approve_if_created_by: "user-name"
```
