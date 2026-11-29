# Changelog

## Unreleased

- `hubctl usage` (spec 12): token usage per day from the hub's LiteLLM metering add-on, grouped
  `--by` day, endpoint, model, user or token, filtered by `--endpoint` (ID or cluster/name),
  `--user` and `--model`, as a table, JSON or CSV (`-o csv`). A date `--to` includes that day.
  Needs gpucloud-api v0.7.0.

- T09: hubctl basics and auth commands: `login` (hidden prompt or `--password-stdin`, token
  `hubctl@<hostname>` with numbered retries on name conflicts), `logout`, `whoami`,
  `token list/create/revoke`, `user list/create/update/set-role/disable/enable/reset-password/delete/passwd`,
  `cluster add/list/get/delete` with name→ID resolution, `kubeconfig` and `kubectl`. HTTPS only, with
  `--ca-file` / `HUB_CA_FILE` and `--proxy-url` (SOCKS5) saved by login and written into kubeconfigs.
  Uses gpucloud-api v0.2.0 and golang.org/x/term v0.48.0.
- T01: repo bootstrap.
