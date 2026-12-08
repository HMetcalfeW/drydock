# Run a live PR review on local kind

Run this on the machine that owns an existing drydock `kind-drydock` cluster. The runner adds a
temporary private Gateway and a caller identity for the review. The active Helm release and global
inference settings stay in place.

The runner hands a credential to programs, so it follows the secret-path rules of the shell scripts
(AGENTS.md, "No secrets"):

- It runs as `/usr/bin/python3 -I`, Python 3.9 or newer.
- No variable of your environment reaches a child, except `TMPDIR`.
- `kubectl`, `helm` and `kind` are the installed checkout's `.bin` binaries, verified against
  `install/binaries.sha256`.
- `docker`, `openssl`, `git` and `go` come from fixed system directories.
- The kubeconfig is rebuilt from the verified `kind get kubeconfig`, and the installed `.kube/config` is
  not read.
- Docker is reached through Docker Desktop's or the system socket.
- Go builds with `GOFLAGS` empty and no workspace, and only from packages that hold files git tracks.

The temporary gateway gets the chart's deny-all ingress NetworkPolicy. The temporary owner token reaches
the review client only on its standard input. The client trusts the temporary CA only through
`DRYDOCK_GATEWAY_CA`.

Choose `--provider standard` when the installed `claude-opus-5-5` inference Gateway route uses
Anthropic or Bedrock. The runner checks that route and uses the existing `kagent-default` harness.
Choose `--provider subscription` if the cluster already has working Claude Code subscription
inference. That mode builds a dedicated reviewer harness with task tools disabled and uses the
existing subscription egress configuration. The `kagent/review` name must be free in subscription
mode. Standard mode can reuse a reviewer whose spec exactly matches the tool-free chart Agent.
See [subscription setup](subscription.md) and [review inputs and validation](pr-review.md).

The command sends one selected review to the configured provider. It can consume provider
credits or Claude Code quota. Review the selected committed content, removed diff text, and
criteria before sending them. Obtain the exact base and head commits yourself.

```sh
review_repo=/absolute/path/to/reviewed-repository
drydock_install=/absolute/path/to/installed/drydock
review_dir=$(mktemp -d "$HOME/.drydock-local-review.XXXXXXXX")
hack/local-review-kind.py \
  --install-root "$drydock_install" \
  --provider standard \
  --repo "$review_repo" --base "$base_sha" --head "$head_sha" \
  --criteria "$HOME/review-criteria.txt" --receipt "$review_dir/receipt.json" \
  -- src/example.go
```

`base_sha` and `head_sha` must be full commit IDs. The receipt must be a new file outside the
reviewed and drydock checkouts. Change `--port` if another local service already uses port 18443.
The temporary tunnel binds to `127.0.0.1` and serves the edge as `https://localhost` with that port.

On success, the summary identifies the task, model, provider, receipt, and Gateway correlation
ID. The receipt contains the validated review. The runner uses the same caller and receipt to
read the result through A2A and MCP and requires HTTP 200 evidence for both paths in the dedicated
Gateway's logs.

The runner polls the original receipt if submission acknowledgement is lost. During cleanup it
closes the tunnel and deletes only resources whose creation UID it recorded. The validated receipt
and result remain readable afterward. The receipt's remote task is tied to the temporary caller
UID and Gateway origin, so a new run cannot reconnect to it after cleanup. If a run leaves an
unresolved receipt, retain it as evidence of the original submission before deciding whether to
authorize a new review. If the process is forcibly killed, inspect resources labeled
`drydock.dev/local-review-run` and their run IDs before removing any leftovers. The local Docker
and KIND image caches retain the images used for the run.

The offline runner tests are included in `make test` and can also run directly.

```sh
/usr/bin/python3 -I -B -m unittest discover -s hack -p 'local_review*_test.py'
```
