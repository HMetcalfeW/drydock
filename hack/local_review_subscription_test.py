import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import local_review_subscription as review


ROOT = Path(__file__).resolve().parents[1]
IMAGE = ROOT / "images" / "claude-review"
DIGEST = "sha256:" + "a" * 64
PREFIX = [
    "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
    "--include-partial-messages", "--strict-mcp-config", "--dangerously-skip-permissions",
]
MODEL = ["--model", "claude-opus-5-5"]


class ReviewerWrapperTest(unittest.TestCase):
    def run_wrapper(self, args, oauth="synthetic-oauth"):
        with tempfile.TemporaryDirectory() as directory:
            wrapper = Path(directory) / "wrapper"
            spy = Path(directory) / "argument-spy"
            spy.write_text(
                "#!/bin/sh\n"
                "if [ \"${ANTHROPIC_API_KEY+x}\" ]; then printf 'api-key-present\\0'; fi\n"
                "if [ \"${CLAUDE_CODE_OAUTH_TOKEN:-}\" ]; then printf 'oauth-present\\0'; fi\n"
                "printf '%s\\0' \"$@\"\n"
                "IFS= read -r line && printf '%s\\0' \"$line\"\n"
            )
            spy.chmod(0o755)
            source = (IMAGE / "claude-wrapper.sh").read_text()
            wrapper.write_text(source.replace("/usr/local/bin/claude", str(spy)))
            return subprocess.run(
                ["/bin/sh", wrapper, *args],
                env={"ANTHROPIC_API_KEY": "synthetic-api-key", "CLAUDE_CODE_OAUTH_TOKEN": oauth},
                input=b'{"type":"user"}\n',
                capture_output=True,
                check=False,
            )

    def test_startup_health_check_keeps_version_command(self):
        run = self.run_wrapper(["--version"], oauth="")
        self.assertEqual(run.returncode, 0)
        self.assertEqual(run.stdout, b'api-key-present\0--version\0{"type":"user"}\0')

    def test_pinned_streaming_argv_keeps_only_review_protocol(self):
        system = ["--append-system-prompt-file", "/safe path/system.txt"]
        resume = ["--resume", "12c3290d-8b62-4b21-8738-1962e80b08f5"]
        run = self.run_wrapper([
            *PREFIX, "--setting-sources", "", "--settings", "/run/settings.json",
            "--permission-prompt-tool", "mcp__kagent_hitl__authorize", *MODEL, *system,
            "--agents", '{"helper":{}}', "--mcp-config", "/run/mcp.json",
            "--plugin-dir", "/first/plugin", "--plugin-dir", "/second/plugin", *resume,
        ])
        self.assertEqual(run.returncode, 0, run.stderr)
        argv = run.stdout.decode().split("\0")[:-1]
        self.assertEqual(argv, [
            "oauth-present", *PREFIX[:-2], "--tools", "", "--setting-sources", "",
            "--disable-slash-commands", "--no-chrome", "--strict-mcp-config",
            "--mcp-config", '{"mcpServers":{}}', "--disallowedTools", "mcp__*",
            *MODEL, *system, *resume, '{"type":"user"}',
        ])

    def test_unexpected_argv_and_missing_oauth_fail_before_exec(self):
        for args, oauth in [
            (["--version", "--help"], "synthetic-oauth"),
            ([*PREFIX, *MODEL, "--add-dir", "/unexpected"], "synthetic-oauth"),
            ([*PREFIX, *MODEL, "--plugin-dir"], "synthetic-oauth"),
            ([*PREFIX, "--model", "claude-sonnet-5-5"], "synthetic-oauth"),
            ([*PREFIX, *MODEL], ""),
        ]:
            with self.subTest(args=args, oauth=bool(oauth)):
                run = self.run_wrapper(args, oauth)
                self.assertEqual(run.returncode, 2)
                self.assertEqual(run.stdout, b"")


class ReviewResourcesTest(unittest.TestCase):
    kubectl = ["kubectl", "--context", "kind-drydock"]
    stock = "\n".join([
        f"172.19.0.2:5000/drydock/claude-subscription@{DIGEST}",
        "kagent-default", "s3://ate-snapshots/kagent/", "placeholder",
    ])

    def test_reviewer_uses_same_pinned_harness_base_as_subscription(self):
        def base(dockerfile):
            return next(line.split()[1] for line in dockerfile.read_text().splitlines() if line.startswith("FROM "))

        upstream = base(ROOT / "images" / "claude-subscription" / "Dockerfile")
        self.assertRegex(upstream, r"^ghcr\.io/kagent-dev/kagent/claude-harness@sha256:[a-f0-9]{64}$")
        self.assertEqual(base(IMAGE / "Dockerfile"), upstream)

    @patch.dict(os.environ, {}, clear=True)
    @patch.object(review, "_run")
    def test_only_the_dedicated_pinned_image_is_published(self, run):
        run.side_effect = [
            self.stock, "stock", "unix:///local/docker.sock",
            "true\n172.19.0.2\n127.0.0.1:5001", "", f"review: digest: {DIGEST} size: 1234",
        ]
        harness, model = review.prepare(ROOT, self.kubectl, "kagent", "pr-review-42")
        self.assertEqual(harness["metadata"], {"name": "pr-review-42", "namespace": "kagent"})
        self.assertEqual(harness["spec"], {
            "claude": {},
            "workload": {"image": f"172.19.0.2:5000/drydock/claude-review@{DIGEST}"},
            "env": [{"name": "CLAUDE_CODE_OAUTH_TOKEN", "value": "kagent-credential-injected"}],
            "substrate": {
                "workerPoolRef": {"name": "kagent-default"},
                "snapshotPolicy": {"location": "s3://ate-snapshots/kagent/"},
            },
        })
        self.assertEqual(model["metadata"], harness["metadata"])
        self.assertEqual(model["spec"], {
            "provider": "Anthropic", "model": "claude-opus-5-5",
            "actorJwt": {"audiences": ["https://api.anthropic.com"]},
        })
        self.assertIn("harnesses.api.kagent.dev", run.call_args_list[0].args[0])
        self.assertIn("egresspolicies.api.kagent.dev", run.call_args_list[1].args[0])
        target = run.call_args_list[4].args[0][-2]
        self.assertRegex(target, r"^127\.0\.0\.1:5001/drydock/claude-review:[a-f0-9]{64}$")
        self.assertEqual(run.call_args_list[4].args[0][-3:], ["-t", target, str(IMAGE)])
        self.assertEqual(run.call_args_list[5].args[0], ["docker", "push", target])
        run.side_effect = [
            self.stock, "stock", "unix:///local/docker.sock",
            "true\n172.19.0.2\n127.0.0.1:5001", "", f"review: digest: {DIGEST} size: 1234",
        ]
        review.prepare(ROOT, self.kubectl, "kagent", "pr-review-43")
        self.assertEqual(run.call_args_list[-1].args[0], ["docker", "push", target])

    @patch.dict(os.environ, {}, clear=True)
    def test_prepare_rejects_non_stock_route_or_nonlocal_registry_before_build(self):
        for responses, diagnostic in [
            ([self.stock.replace("placeholder", "invalid")], "stock configuration"),
            ([self.stock, ""], "stock authentication route"),
            ([self.stock, "stock", "ssh://example.invalid"], "local Docker socket"),
            ([self.stock, "stock", "unix:///local/docker.sock",
              "true\n172.19.0.2\n0.0.0.0:5001"], "loopback binding"),
            ([self.stock, "stock", "unix:///local/docker.sock",
              "true\n172.19.0.3\n127.0.0.1:5001"], "running local kind registry"),
        ]:
            with self.subTest(diagnostic=diagnostic), patch.object(review, "_run", side_effect=responses) as run:
                with self.assertRaisesRegex(RuntimeError, diagnostic):
                    review.prepare(ROOT, self.kubectl, "kagent", "pr-review-42")
                self.assertEqual(run.call_count, len(responses))


if __name__ == "__main__":
    unittest.main()
