# Changelog

## Unreleased

- T09: hubctl basics and auth commands: `login` (hidden prompt or `--password-stdin`, token
  `hubctl@<hostname>` with numbered retries on name conflicts), `logout`, `whoami`,
  `token list/create/revoke`, `user list/create/update/set-role/disable/enable/reset-password/delete/passwd`,
  `cluster add/list/get/delete` with name→ID resolution, `kubeconfig` and `kubectl`. HTTPS only, with
  `--ca-file` / `HUB_CA_FILE` and `--proxy-url` (SOCKS5) saved by login and written into kubeconfigs.
  Uses gpucloud-api v0.2.0 and golang.org/x/term v0.48.0.
- T01: repo bootstrap.
