# gpucloud-cli

[![ci](https://github.com/jxdn/gpucloud-cli/actions/workflows/ci.yaml/badge.svg)](https://github.com/jxdn/gpucloud-cli/actions/workflows/ci.yaml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)

hubctl, the command-line client for NUS-IT GPU Cloud.

> **Status: pre-alpha.** Under construction, not for production use.

Part of **NUS-IT GPU Cloud**: a self-hosted control plane that connects Kubernetes clusters, deploys and exposes LLM inference endpoints (OpenAI-compatible), and gives you kubectl from a web portal or CLI.
Start at [gpucloud-platform](https://github.com/jxdn/gpucloud-platform): [quickstart](https://github.com/jxdn/gpucloud-platform#quickstart) (`make demo`), [connecting a cluster](https://github.com/jxdn/gpucloud-platform#connecting-a-real-cluster), [security notes](https://github.com/jxdn/gpucloud-platform#security-notes) and [troubleshooting](https://github.com/jxdn/gpucloud-platform#troubleshooting).

## Development

```bash
make lint    # golangci-lint
make test    # go test -race ./...
make build   # binaries into ./bin
```

For work across repos, clone [gpucloud-platform](https://github.com/jxdn/gpucloud-platform) and run
`make workspace`: it clones the sibling repos into one folder and writes a `go.work`.

## Usage

```bash
# Log in once: saves the hub URL, CA file, proxy and an API token
hubctl login --hub https://10.0.0.5 --ca-file gpucloud-ca.pem --username admin

hubctl cluster add edge-1            # prints the agent install command (shown once)
hubctl cluster list
hubctl inference deploy qwen-small --cluster edge-1 --runtime llamacpp \
  --model Qwen/Qwen2.5-0.5B-Instruct-GGUF:qwen2.5-0.5b-instruct-q4_k_m.gguf --wait
hubctl inference url edge-1/qwen-small
hubctl kubectl edge-1 -- get pods -A
hubctl logout
```

Local dev: the default hub is `https://localhost:8443`, so `hubctl login --ca-file .dev/ca.pem` is enough.

### HTTPS, CA and proxy

- The hub must be `https://`; `http://` URLs are refused. There is **no `--insecure` flag**.
- A hub with a private CA (Caddy `tls internal`, internal IP): pass `--ca-file ca.pem` (or `HUB_CA_FILE`).
  `hubctl login` saves the path, and kubeconfigs get `certificate-authority-data`. If the certificate
  can't be verified, the error says to use `--ca-file`.
- Hub reachable only through SOCKS (`ssh -D 1080 jump-host`): `--proxy-url socks5://127.0.0.1:1080`.
  `hubctl login` saves it, and kubeconfigs get `proxy-url`. Without the flag, `HTTPS_PROXY` (with
  `NO_PROXY`) and then `ALL_PROXY` are honoured; `socks5://`, `socks5h://`, `http://` and `https://` work.

### Settings and credentials

| Setting | Precedence |
|---|---|
| Hub | `--hub` > `HUB_URL` > saved login > `https://localhost:8443` |
| CA | `--ca-file` > `HUB_CA_FILE` > saved login |
| Proxy | `--proxy-url` > saved login > `HTTPS_PROXY` / `ALL_PROXY` |
| API token | `--token` > `HUB_TOKEN` > saved login |

The saved login is `~/.config/hubctl/config.json` (or `$XDG_CONFIG_HOME/hubctl/config.json`, or
`$HUBCTL_CONFIG`), mode `0600`. It holds the API token, never the password. The saved CA, proxy and
token are only used for the saved hub: pointing `--hub` elsewhere never sends the token there.
Every command except `login`, `user passwd` and `version` fails with
`not logged in: run hubctl login` when no token is found.

Global flags: `--hub`, `--ca-file`, `--proxy-url`, `--token`, `-o table|json` (default `table`).

### Command reference

| Command | What it does |
|---|---|
| `hubctl login [--provider id] [--username u] [--password-stdin] [--expires 720h]` | Prompts for the password without echo (or reads the first stdin line), then `POST /api/v1/auth/token` with token name `hubctl@<hostname>` (30 days by default). If that name is taken it tries `hubctl@<hostname>-2` … `-5`; each try counts against the hub's login rate limit. Saves hub, CA, proxy and token. A user who must change their password is told to run `hubctl user passwd` |
| `hubctl logout` | Revokes the saved token (`DELETE /api/v1/tokens/{id}`) and deletes the config file. Kubeconfigs with that token stop working |
| `hubctl whoami` | `GET /api/v1/auth/me` |
| `hubctl token list [--all]` | Your tokens; `--all`: every user's (admin) |
| `hubctl token create <name> [--expires 720h]` | Prints the secret once, alone on stdout (`hubctl token create ci > token`) |
| `hubctl token revoke <id\|name>` | Your token by ID or name; admins: anyone's by ID |
| `hubctl user list` | All users (admin) |
| `hubctl user create <username> --role r [--display-name] [--email] [--password-stdin]` | Alias `add`. Local user (admin); `--role` is `admin`, `operator`, `user` or `viewer` (a `user` calls models and runs the platform's apps but sees no clusters and has no kubectl). Prints the generated temporary password once, unless you chose it with `--password-stdin` |
| `hubctl user update <user> [--role r] [--disabled=true\|false] [--billing-code c]` | Admin. `<user>` is an ID or a username; `--billing-code ""` clears the code |
| `hubctl user set-role <user> <role>` / `disable <user>` / `enable <user>` | Shortcuts for `update` (admin) |
| `hubctl user reset-password <user>` | New temporary password, printed once (admin) |
| `hubctl user delete <user>` | Deletes the user, their sessions and tokens (admin) |
| `hubctl user passwd [--username u] [--password-stdin]` | Change your own password (local users), see below |
| `hubctl cluster add <name> [--wait] [--timeout 5m]` | Admin. Prints the agent install command (it holds the agent token, shown once) and, for a private CA (`caRequired`), how to get `gpucloud-ca.pem` and its SHA-256. `--wait` polls until the agent connects |
| `hubctl cluster list` / `get <name\|id>` / `delete <name\|id>` | Names resolve to IDs through the list. `delete` removes the cluster from the hub only and prints how to remove the agent |
| `hubctl runtime list` | The runtimes the hub offers (mock only when the hub enables it), with defaults and an example model |
| `hubctl inference deploy <name> --cluster <c> --runtime <r> --model <m> [--gpus N] [--replicas N] [--cpu q] [--memory q] [--arg X]... [--env K=V]... [--wait] [--timeout 30m]` | Operator. `--gpus` / `--replicas` are sent only when given (else the runtime defaults). `--arg` and `--env` repeat; values may contain `,` and `=` (use `--arg=--flag=value`). Checks the request against `GET /api/v1/runtimes` first, showing every field error at once; the hub validates again. `--wait` polls until Ready (prints the URL) or Failed, exiting 1 on Failed or timeout; with `-o json` it prints only the final endpoint |
| `hubctl inference list [--cluster c]` | All endpoints, or one cluster's, including those being deleted. The `user` role gets NAME, ID, PHASE, MODEL and URL only (no clusters, so no `--cluster`, and endpoints are addressed by ID) |
| `hubctl inference get <id\|cluster/name>` | `<cluster>` is a cluster name or ID. The table lists env names only; `-o json` shows the values |
| `hubctl inference delete <id\|cluster/name>` | Operator. The hub answers at once with phase `Deleting` |
| `hubctl inference url <id\|cluster/name>` | Prints the OpenAI-compatible base URL (`{hub}/ep/{id}/v1`); warns on stderr when the endpoint is not Ready. Calls need `Authorization: Bearer $HUB_TOKEN` |
| `hubctl usage [--from d] [--to d] [--by day\|endpoint\|model\|user\|token[,day]] [--endpoint <id\|cluster/name>] [--user <name>] [--model m]` | Token usage per UTC day from the hub's LiteLLM add-on (spec 12). `--from`/`--to` take a date or an RFC 3339 time; a date `--to` includes that day (hubctl sends the next midnight); default: the last 7 days. `--by` is one dimension, optionally with `day` (`day,endpoint`). Everyone but admins sees their own usage (`--user` can only name yourself); admins see everyone's. Tables end with a TOTAL line. `-o csv` downloads `/api/v1/usage/export.csv` (`-o csv` is accepted only here). Failed calls count as errors with LiteLLM's estimated input tokens; new calls appear about 10 s later |
| `hubctl billing usage [--from d] [--to d] [--by month\|day[,user,model,cluster,pod]] [--kind gpu\|disk] [--user <name>]` | GPU-hours and GiB-months with their cost (spec 13 §10.1), in the hub's billing time zone; default: this month so far. A date `--to` includes that day. Users see their own, admins everyone's. `-o csv` exports one row per pod, month, kind and unit price |
| `hubctl billing statement [--month YYYY-MM]` | Per-user GPU, disk and total cost of a month, with billing codes; "final" once the month has ended |
| `hubctl billing prices [--history]` / `hubctl billing prices set gpu <model> <price> \| set disk <price> [--from t]` | Prices in effect and upcoming; admins see the history and set prices (per GPU-hour, per GiB-month of 730 h; up to 6 decimals; never in the past) |
| `hubctl kubeconfig <cluster>` (or `--cluster <name\|id>`) | Prints a kubeconfig: server `{hub}/k8s/{clusterId}`, your token (or `--token`), `certificate-authority-data`, `proxy-url`. Treat it as a secret. The `user` role has no kubectl through the hub: `kubeconfig` and `kubectl` say so |
| `hubctl kubectl <cluster> -- <args...>` (or `--cluster`) | Writes a temporary `0600` kubeconfig, runs `kubectl --kubeconfig <tmp> <args>` with your terminal, deletes the file and exits with kubectl's code. `HUBCTL_KUBECTL` overrides the kubectl binary |
| `hubctl version` | |

Kubeconfigs are JSON (kubectl reads JSON kubeconfigs like YAML), so hubctl needs no YAML library.

### GPU pods (`hubctl pod`)

A GPU pod is a container with GPUs and a disk (`/workspace`) on a connected cluster. These
commands work for every role, `user` included (they never call `/api/v1/clusters`).

```sh
hubctl pod offers --model H100 --gpus 2          # free GPUs by model, CUDA and disk
hubctl pod templates
hubctl pod create my-pod --cluster gpu-a --model H100 --gpus 1 --template jupyter-pytorch --wait
hubctl pod exec my-pod                           # login shell (bash, else sh)
hubctl pod port-forward my-pod 8888 --show-token # prints the /lab?token= URL
hubctl pod ssh my-pod -- nvidia-smi              # SSH (OpenSSH client on PATH)
hubctl pod ssh-config my-pod >> ~/.ssh/config    # then ssh hubctl-my-pod, scp, VS Code Remote-SSH
hubctl pod cp ./data my-pod:/workspace/         # copy up (tar; -v lists files)
hubctl pod cp my-pod:/workspace/out ./out       # copy down
hubctl pod logs my-pod -f
hubctl pod stop my-pod                           # frees the GPU, keeps the disk
hubctl pod delete my-pod                         # asks for the name; --yes in scripts
```

`create` takes `--gpu-product` (the exact label from `offers`) or `--model` (picks a fitting
offer on the cluster). `--env KEY=VALUE`, `--port PORT[:name]`, `--command` and `--arg` repeat;
unset ones keep the template's. Pods are named or given by ID (`hubctl pod list` shows both).
`port-forward` takes `REMOTE`, `LOCAL:REMOTE` or `:REMOTE` (a free local port), only for ports the
pod declares, and goes through the hub with SPDY over WebSocket (falling back to SPDY), using the
same proxy as the other commands. When `--ca-file` (or its config) is set, port-forward trusts
only that CA, not the system pool as well.

`pod ssh` needs the hub's pod tools (`HUB_POD_TOOLS_IMAGE`; the hub then runs an SSH server on
port 2222 in every pod). It adds your public key (`-i <private key>`, else
`~/.ssh/id_ed25519.pub`, `id_ecdsa.pub` or `id_rsa.pub`) to the pod through the terminal API, then
runs `ssh` with `ProxyCommand hubctl pod ssh-proxy <podId>`: no inbound port is opened. The login
user is the template's (`jovyan` for Jupyter, `root` for the others); custom images need
`--user`. Arguments after `--` go to ssh after the host. The pod's host key is kept on its disk
and checked as `hubctl-<podId>` in `known_hosts`. Keys are not kept across pod restarts, so the
`ssh-config` block's ProxyCommand adds the key again on every connection (`ssh-proxy --key`). The
ProxyCommand names this hubctl and hub, never the token: it uses the saved login (or `HUB_TOKEN`).

### `hubctl user passwd`

The hub accepts `POST /api/v1/auth/password` only from a browser session, not from an API token.
So `hubctl user passwd` signs in with your current password (`POST /api/v1/auth/login`, cookie kept
in memory only), changes the password with `Origin` set to the `--hub` origin (the hub's CSRF check
expects `HUB_PUBLIC_URL`), then signs out. Your other browser sessions end; API tokens keep working.
It needs no saved login, so it is also the way out when `hubctl login` says a password change is
required:

```bash
hubctl user passwd --hub https://10.0.0.5 --ca-file gpucloud-ca.pem --username admin
hubctl login --hub https://10.0.0.5 --ca-file gpucloud-ca.pem --username admin
```

With `--password-stdin`, stdin holds two lines: the current password, then the new one.

## License

Apache License 2.0. See [LICENSE](LICENSE).
