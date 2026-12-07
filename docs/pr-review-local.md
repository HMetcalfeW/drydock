# Run a live PR review on local kind

Run this on the machine that owns an existing drydock `kind-drydock` cluster. The runner uses
Python 3.9 or newer, Go, OpenSSL, a local Docker context, and the installed checkout's `.bin`
tools and `.kube/config`. It adds a temporary private Gateway and a caller identity for the
review. The active Helm release and global inference settings stay in place.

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
python3 -B hack/local-review-kind.py \
  --install-root "$drydock_install" \
  --bin-dir "$drydock_install/.bin" \
  --kubeconfig "$drydock_install/.kube/config" \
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
python3 -B -m unittest discover -s hack -p 'local_review*_test.py'
```
