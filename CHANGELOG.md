# Changelog

## Unreleased

- P2-3, SSH (spec 13 §10.4; needs gpucloud-api v0.14.0 and a hub with `HUB_POD_TOOLS_IMAGE`):
  `hubctl pod ssh <pod> [-i key] [--user u] [-- ssh args]` adds the public key with a piped exec
  and runs ssh (replacing hubctl; Windows: runs it) with `ProxyCommand hubctl pod ssh-proxy` and
  `HostKeyAlias hubctl-<podId>`; `pod ssh-proxy <pod> [--key pub]` forwards port 2222 to
  stdin/stdout (messages on stderr only); `pod ssh-config <pod> [-i] [--user]` prints a Host
  block for `~/.ssh/config` and VS Code Remote-SSH. Port-forward code now shares `restConfig`.

- P2-1, billing (spec 13 §10.1; needs gpucloud-api v0.11.0): `hubctl billing usage [--from
  --to --by --kind --user] [-o table|json|csv]`, `billing statement [--month]`, `billing prices
  [--history]` and `billing prices set gpu MODEL PRICE | set disk PRICE [--from]` (decimal
  amounts parsed exactly), `user update --billing-code`, and a PRICE/GPU-H column on
  `pod offers`.

- P1-6, `hubctl pod` (spec 13; needs gpucloud-api v0.9.0): `offers`, `templates`, `create`
  (`--wait`), `list [--all]`, `get [--show-env --show-token]`, `stop`, `start`, `restart`,
  `delete` (name confirmation or `--yes`), `logs [-f --tail --previous]`, `exec` (the hub's
  WebSocket terminal protocol, raw mode and resize; exits with the shell's exit code) and `port-forward` (client-go, WebSocket then
  SPDY, always with `?ports=`). Pods by name or ID; no pod command calls `/clusters`. Adds
  coder/websocket v1.8.15 and k8s.io/client-go v0.37.2 (stripped binary 7.9 MB → 14.2 MB).

- P1-0, the `user` role (doc 10 §2; needs gpucloud-api v0.8.0): `hubctl user create/update
  --role user` and `user set-role <u> user`. `hubctl kubeconfig` and `hubctl kubectl` tell a user
  their role has no kubectl access. `hubctl inference list/get` show a user the endpoint summary
  (name, ID, phase, model, URL; `-o json` has only those fields); `--cluster` and
  `<cluster>/<name>` point them to IDs instead.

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
