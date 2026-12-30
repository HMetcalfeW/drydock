# Run a live PR review on local kind

Run this on the machine that owns an existing drydock `kind-drydock` cluster. The runner adds a
temporary private Gateway and a caller identity for the review. It leaves the active Helm release
and the global inference settings in place.

The runner hands a credential to programs, so it follows the secret-path rules of the shell scripts
(AGENTS.md, "No secrets"):

- It runs as `/usr/bin/python3 -I`, Python 3.9 or newer.
- No variable of your environment reaches a child process, except `TMPDIR`.
- `kubectl`, `helm` and `kind` are the installed checkout's `.bin` binaries, verified against
  `install/binaries.sha256`.
- `docker`, `openssl`, `git` and `go` come from fixed system directories.
- The runner rebuilds the kubeconfig from the verified `kind get kubeconfig`. It does not read the
  installed `.kube/config`.
- It refuses a `charts/drydock` that holds a file git does not track, ignored or not, and a `charts`
  or `charts/drydock` that is a link.
- The runner reaches Docker through Docker Desktop's socket or the system socket.
- Go builds with `GOFLAGS` empty and no workspace, and only from packages that hold files git tracks.

The temporary gateway gets the chart's deny-all ingress NetworkPolicy. The temporary owner token
reaches the review client only on its standard input. The client trusts the temporary CA only
through `DRYDOCK_GATEWAY_CA`.

Choose `--provider standard` when the installed `claude-opus-5-6` inference Gateway route uses
Anthropic or Bedrock. The runner checks that route and uses the existing `kagent-default` harness.
Choose `--provider subscription` when the cluster already has working Claude Code subscription
inference. That mode builds a dedicated reviewer harness with task tools disabled. It uses the
existing subscription egress configuration. The `kagent/review` name must be free in subscription
mode. Standard mode can reuse a reviewer whose spec exactly matches the chart Agent. See
[subscription setup](subscription.md) and [review inputs and validation](pr-review.md).

The command sends one selected review to the configured provider. It can use up provider credits or
Claude Code quota. Before you send it, check the selected committed content, the removed diff text
and the criteria. Get the exact base and head commits yourself.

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

On success, the summary names the task, the model, the provider, the receipt and the Gateway
correlation ID. The receipt contains the validated review. The runner reads the result through A2A
and MCP with the same caller and receipt. It requires HTTP 200 evidence for both paths in the
dedicated Gateway's logs.

If the runner loses the submission acknowledgement, it polls the original receipt. During cleanup it
closes the tunnel and deletes only the resources whose creation UID it recorded. The validated
receipt and result stay readable afterward. The receipt's remote task is tied to the temporary
caller UID and the Gateway origin, so a new run cannot reconnect to it after cleanup. If a run
leaves an unresolved receipt, keep it as evidence of the original submission before you decide
whether to authorize a new review. If something kills the process, inspect the resources labeled
`drydock.dev/local-review-run` and their run IDs before you remove any leftovers. The local Docker
and kind image caches keep the images the run used.

`make test` runs the offline runner tests. You can also run them directly:

```sh
/usr/bin/python3 -I -B -m unittest discover -s hack -p 'local_review*_test.py'
```
