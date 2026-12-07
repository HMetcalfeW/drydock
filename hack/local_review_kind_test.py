"""Offline tests for the owner-operated review runner."""

import importlib.util
import contextlib
import errno
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch


spec = importlib.util.spec_from_file_location("local_review_kind", Path(__file__).with_name("local-review-kind.py"))
runner = importlib.util.module_from_spec(spec)
spec.loader.exec_module(runner)

CORRELATION = "drydock-acceptance-0123456789abcdef0123456789abcdef"
UID = "01234567-89ab-cdef-0123-456789abcdef"


def result(stdout="", returncode=0, stderr=""):
    return subprocess.CompletedProcess([], returncode, stdout, stderr)


class LocalReviewTest(unittest.TestCase):
    def test_only_local_docker_socket_can_supply_the_api_endpoint(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp)
            bindir = root / ".bin"
            bindir.mkdir()
            config = root / ".kube/config"
            config.parent.mkdir()
            config.touch()
            for name in ("kubectl", "helm", "kind"):
                binary = bindir / name
                binary.touch()
                binary.chmod(0o700)
            with patch.object(runner, "run", side_effect=[
                result("desktop-linux\n"), result("unix:///local/docker.sock\n"), result("127.0.0.1:51234\n")
            ]):
                cmd = runner.local_kubectl(root, bindir, config, {})
                self.assertEqual(cmd[:5], [str(bindir / "kubectl"), "--kubeconfig", str(config),
                                           "--context", "kind-drydock"])
                self.assertIn("https://127.0.0.1:51234", cmd)
                self.assertIn("--insecure-skip-tls-verify=false", cmd)
            with patch.object(runner, "run", side_effect=[result("remote"), result("tcp://example.invalid:2376")]) as call:
                with self.assertRaisesRegex(runner.ReviewError, "local Unix socket"):
                    runner.local_kubectl(root, bindir, config, {})
                self.assertEqual(call.call_count, 2)

    def test_standard_provider_requires_the_live_opus_gateway_route(self):
        model = {"spec": {"model": runner.OPUS, "provider": "OpenAI", "openAI": {"baseUrl": runner.GATEWAY_BASE}}}
        backend = {"spec": {"provider": "Anthropic", "parentRefs": [
            {"group": "gateway.networking.k8s.io", "kind": "Gateway", "name": "inference-gateway", "sectionName": "http"}
        ]}}
        with patch.object(runner, "get", side_effect=[model, backend]), patch.object(runner, "run") as run:
            self.assertEqual(runner.require_live_opus([], {}), "Anthropic")
            self.assertEqual(run.call_args.args[0][-2:], ["-o", "name"])
        backend["spec"]["provider"] = "OpenAI"
        backend["spec"]["baseURL"] = "http://mock-llm.drydock-inference.svc.cluster.local:8080/v1"
        with patch.object(runner, "get", side_effect=[model, backend]) as get:
            with self.assertRaisesRegex(runner.ReviewError, "live Anthropic or Bedrock"):
                runner.require_live_opus([], {})
            self.assertEqual(get.call_count, 2)

    def test_only_confirmed_uids_are_deleted_in_reverse_order(self):
        owned = runner.OwnedResources(["kubectl"], CORRELATION, {})
        account = {"apiVersion": "v1", "kind": "ServiceAccount",
                   "metadata": {"namespace": "kagent", "name": "review-local-owner"}}
        role = {"apiVersion": "rbac.authorization.k8s.io/v1", "kind": "ClusterRole",
                "metadata": {"name": "review-local-tokenreview"}}
        metadata = result(f"{UID}\t{CORRELATION}")
        with patch.object(runner, "run", side_effect=[result(UID), result(UID), metadata, result(), metadata, result()]) as call:
            owned.create(account)
            owned.create(role)
            self.assertTrue(owned.cleanup())
            requests = call.call_args_list
        for request in requests[:2]:
            self.assertEqual(json.loads(request.kwargs["stdin"])["metadata"]["labels"][runner.OWNER_LABEL], CORRELATION)
            self.assertEqual(request.args[0][1:4], ["create", "-f", "-"])
        for request in requests[3::2]:
            self.assertEqual(request.args[0][1:3], ["delete", "--raw"])
            self.assertEqual(json.loads(request.kwargs["stdin"])["preconditions"], {"uid": UID})
            self.assertTrue(request.kwargs["discard_stdout"])
        self.assertTrue(requests[3].args[0][3].endswith("/clusterroles/review-local-tokenreview"))
        self.assertTrue(requests[5].args[0][3].endswith("/namespaces/kagent/serviceaccounts/review-local-owner"))

    def test_timeout_after_create_reconciles_only_projected_secret_metadata(self):
        secret = {"apiVersion": "v1", "kind": "Secret",
                  "metadata": {"namespace": "kagent", "name": "review-local-tls"},
                  "data": {"tls.key": "synthetic hidden data"}}
        owned = runner.OwnedResources(["kubectl"], CORRELATION, {})
        with patch.object(runner.time, "sleep"), patch.object(runner, "run", side_effect=[
            runner.ReviewError("create timed out"), result(), result(f"{UID}\t{CORRELATION}"), result(),
        ]) as command:
            with self.assertRaisesRegex(runner.ReviewError, "timed out"):
                owned.create(secret)
            self.assertTrue(owned.cleanup())
        for projection in command.call_args_list[1:3]:
            self.assertEqual(projection.args[0], ["kubectl", "-n", "kagent", "get", "secrets", "review-local-tls",
                                                   "--ignore-not-found", "-o", runner.OWNER_FIELDS])
            self.assertNotIn("stdin", projection.kwargs)
        delete = command.call_args_list[3]
        self.assertEqual(delete.args[0][1:4], ["delete", "--raw", "/api/v1/namespaces/kagent/secrets/review-local-tls"])
        self.assertEqual(json.loads(delete.kwargs["stdin"])["preconditions"], {"uid": UID})
        self.assertNotIn("synthetic hidden data", delete.kwargs["stdin"])

    def test_cleanup_refuses_preexisting_and_replaced_objects(self):
        account = {"apiVersion": "v1", "kind": "ServiceAccount",
                   "metadata": {"namespace": "kagent", "name": "review-local-owner"}}
        replaced_uid = "12345678-90ab-cdef-0123-456789abcdef"
        for acknowledged, stdout in (
            (False, f"{UID}\tother-session"),
            (True, f"{replaced_uid}\t{CORRELATION}"),
            (True, f"{UID}\t"),
        ):
            with self.subTest(acknowledged=acknowledged, replacement=stdout):
                owned = runner.OwnedResources(["kubectl"], CORRELATION, {})
                create = result(UID) if acknowledged else runner.ReviewError("alreadyexists")
                stream = io.StringIO()
                with patch.object(runner, "run", side_effect=[create, result(stdout)]) as command, \
                        contextlib.redirect_stderr(stream):
                    if acknowledged:
                        owned.create(account)
                    else:
                        with self.assertRaisesRegex(runner.ReviewError, "alreadyexists"):
                            owned.create(account)
                    self.assertFalse(owned.cleanup())
                self.assertIn("unowned or replaced object left alone", stream.getvalue())
                self.assertEqual(command.call_count, 2)

    def test_unresolved_create_leaves_uncertain_cleanup_diagnostic(self):
        account = {"apiVersion": "v1", "kind": "ServiceAccount",
                   "metadata": {"namespace": "kagent", "name": "review-local-owner"}}
        owned = runner.OwnedResources(["kubectl"], CORRELATION, {})
        stream = io.StringIO()
        with patch.object(runner.time, "sleep"), contextlib.redirect_stderr(stream), \
                patch.object(runner, "run", side_effect=[runner.ReviewError("create timed out"), *[result()] * 3]) as command:
            with self.assertRaisesRegex(runner.ReviewError, "timed out"):
                owned.create(account)
            self.assertFalse(owned.cleanup())
        self.assertIn("creation outcome is uncertain", stream.getvalue())
        self.assertEqual(command.call_count, 4)

    def test_cleanup_and_command_errors_report_safe_diagnostics(self):
        account = {"apiVersion": "v1", "kind": "ServiceAccount",
                   "metadata": {"namespace": "kagent", "name": "review-local-owner"}}
        owned = runner.OwnedResources(["kubectl"], CORRELATION, {})
        stream = io.StringIO()
        with patch.object(runner, "run", side_effect=[
            result(UID), result(f"{UID}\t{CORRELATION}"), result(returncode=1, stderr="synthetic hidden detail"),
        ]):
            owned.create(account)
            with contextlib.redirect_stderr(stream):
                self.assertFalse(owned.cleanup())
        self.assertIn(CORRELATION, stream.getvalue())
        self.assertIn("/api/v1/namespaces/kagent/serviceaccounts/review-local-owner", stream.getvalue())
        self.assertNotIn("synthetic hidden detail", stream.getvalue())
        with patch.object(runner.subprocess, "run", side_effect=OSError(errno.EPERM, "synthetic hidden detail")):
            with self.assertRaisesRegex(runner.ReviewError, r"^preflight could not start \(operation not permitted\)$"):
                runner.run(["kubectl"], "preflight")

    def test_tunnel_uses_unbounded_kubernetes_request_and_local_gateway_service(self):
        with tempfile.TemporaryDirectory() as temp:
            child = Mock()
            child.poll.return_value = None
            with patch.object(runner.subprocess, "Popen", return_value=child) as start, \
                    patch.object(runner, "wait_for_tunnel") as ready:
                with runner.gateway_tunnel(["kubectl", "--request-timeout=15s"], "review-fixture", Path(temp), 18443, {}):
                    child.terminate.assert_not_called()
                ready.assert_called_once()
                child.terminate.assert_called_once()
                child.wait.assert_called_once_with(timeout=10)
                self.assertEqual(start.call_args.args[0][-5:], [
                    "port-forward", "--request-timeout=0", "--address=127.0.0.1", "svc/review-fixture", "18443:443",
                ])

    def test_generated_leaf_is_locally_trusted_and_has_localhost_san(self):
        execute = runner.run

        def command(argv, *args, **kwargs):
            if argv[0] == "kubectl":
                return result('{"kind":"Secret"}')
            return execute(argv, *args, **kwargs)

        with tempfile.TemporaryDirectory() as temp, patch.object(runner, "run", side_effect=command):
            folder = Path(temp)
            ca, secret = runner.make_tls(["kubectl"], folder, "fixture", {})
            leaf = folder / "leaf.pem"
            self.assertEqual(secret["kind"], "Secret")
            execute(["openssl", "verify", "-purpose", "sslserver", "-CAfile", str(ca), str(leaf)], "verify fixture CA")
            cert = execute(["openssl", "x509", "-in", str(leaf), "-noout", "-text"], "read fixture certificate")
            self.assertIn("DNS:localhost", cert.stdout)
            self.assertFalse((folder / "ca.key").exists())
            self.assertFalse((folder / "leaf.key").exists())

    def test_subscription_requires_egress_applied_as_well_as_agent_ready(self):
        review = {"kind": "Agent", "metadata": {"name": "review"}, "spec": {"template": {"inline": {}}}}
        preparer = Mock(return_value=({"kind": "Harness"}, {"kind": "ModelConfig"}))
        owned = Mock()
        with patch.dict(sys.modules, {"local_review_subscription": SimpleNamespace(prepare=preparer)}), \
                patch.object(runner, "render", return_value=[review]), \
                patch.object(runner, "get", return_value=None), patch.object(runner, "run") as wait:
            runner.ensure_reviewer(None, ["kubectl"], owned, "subscription", "test", {})
        self.assertEqual([call.args[0]["kind"] for call in owned.create.call_args_list], ["Harness", "ModelConfig", "Agent"])
        self.assertEqual(review["spec"]["egressPolicyRefs"], [{"name": "claude-subscription"}])
        self.assertEqual([call.args[0][4] for call in wait.call_args_list], [
            "--for=condition=Ready", "--for=condition=EgressPoliciesApplied",
        ])

    def test_review_recovers_same_receipt_then_verifies_mcp(self):
        with tempfile.TemporaryDirectory() as temp:
            receipt = Path(temp) / "receipt.json"
            args = SimpleNamespace(receipt=receipt, repo=temp, base="a" * 40, head="b" * 40,
                                   criteria="criteria.txt", paths=["file.go"], timeout=10)
            client_env = {"DRYDOCK_GATEWAY_ACCEPTANCE_ID": CORRELATION, "SSL_CERT_FILE": "local-ca.pem"}
            commands = []

            def request(argv, _operation, **kwargs):
                commands.append(argv[1])
                self.assertEqual(kwargs["env"], client_env)
                if argv[1] == "submit":
                    receipt.write_text(json.dumps({"state": "SUBMISSION_UNRESOLVED"}), encoding="utf-8")
                    raise runner.ReviewError("submit review timed out")
                if argv[1] == "get":
                    if commands.count("get") == 1:
                        return result(returncode=1)
                    receipt.write_text(json.dumps({"state": "TASK_STATE_COMPLETED",
                                                   "result": {"findings": []}}), encoding="utf-8")
                return result()

            with patch.object(runner, "run", side_effect=request), patch.object(runner.time, "sleep"):
                saved = runner.run_review(Path("/pr-review"), args, client_env)
            self.assertEqual(commands, ["submit", "get", "get", "verify-mcp"])
            self.assertEqual(saved["result"], {"findings": []})

    def test_terminal_invalid_review_does_not_attempt_mcp(self):
        with tempfile.TemporaryDirectory() as temp:
            receipt = Path(temp) / "receipt.json"
            args = SimpleNamespace(receipt=receipt, repo=temp, base="a" * 40, head="b" * 40,
                                   criteria="criteria.txt", paths=["file.go"], timeout=10)

            def request(argv, *_args, **_kwargs):
                self.assertIn(argv[1], {"submit", "get"})
                receipt.write_text(json.dumps({"state": "TASK_STATE_COMPLETED"}), encoding="utf-8")
                return result(returncode=1)

            with patch.object(runner, "run", side_effect=request) as call:
                with self.assertRaisesRegex(runner.ReviewError, "validated result"):
                    runner.run_review(Path("/pr-review"), args, {})
                self.assertEqual(call.call_count, 2)
                self.assertTrue(receipt.exists())

    def test_gateway_logs_require_both_exact_paths_and_matching_successful_request(self):
        def event(path, status=200, correlation=CORRELATION):
            return json.dumps({"drydock_acceptance_id": correlation, "drydock_path": path, "http.status": status})

        logs = "\n".join([event("/mcp"), event("/agents/kagent/review", 502),
                          event("/agents/kagent/review", correlation=CORRELATION + "a"),
                          event("/agents/kagent/review/.well-known/agent-card.json"), "startup info"])
        self.assertEqual(runner.logged_paths(logs, CORRELATION), {"/mcp"})
        fields = json.loads(event("/agents/kagent/review"))
        self.assertEqual(runner.logged_paths(logs + "\n" + json.dumps({"fields": fields}), CORRELATION), runner.ROUTES)
        with self.assertRaisesRegex(runner.ReviewError, "invalid Gateway evidence"):
            runner.logged_paths(logs, CORRELATION + "a")

    def test_filter_context_copies_only_declared_build_inputs(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve() / "source"
            scratch = Path(temp) / "scratch"
            expected = {"go.mod", "go.sum", "images/orchestration-filter/Dockerfile",
                        "cmd/orchestration-filter/main.go", "internal/orchestration/filter.go"}
            for name in expected | {"install/versions.env", ".kube/config", "internal/orchestration/filter_test.go"}:
                file = root / name
                file.parent.mkdir(parents=True, exist_ok=True)
                file.write_text("synthetic fixture\n", encoding="utf-8")
            with patch.object(runner, "ROOT", root), patch.object(runner, "run", return_value=result()) as call:
                image = runner.build_filter(root / ".bin", scratch, {})
                image_again = runner.build_filter(root / ".bin", scratch, {})
            self.assertRegex(image, r"^drydock/orchestration-filter:local-[0-9a-f]{24}$")
            self.assertEqual(image, image_again)
            context = scratch / "filter-context"
            self.assertEqual({str(path.relative_to(context)) for path in context.rglob("*") if path.is_file()}, expected)
            self.assertEqual(call.call_args_list[1].args[0][-2:], ["--name", "drydock"])

    def test_receipt_and_criteria_must_be_safe_for_local_review(self):
        with tempfile.TemporaryDirectory() as temp:
            folder = Path(temp)
            repo = folder / "checkout"
            repo.mkdir()
            criteria = folder / "criteria.txt"
            criteria.touch()
            env_criteria = folder / "fixture.env"
            env_criteria.touch()
            arguments = ["--provider", "standard", "--repo", str(repo), "--base", "a" * 40, "--head", "b" * 40]
            parsed = runner.parse_args([*arguments, "--criteria", str(criteria),
                                       "--receipt", str(folder / "receipt.json"), "--", "example.go"])
            self.assertEqual(parsed.receipt, (folder / "receipt.json").resolve())
            for receipt, supplied_criteria, path, expected in (
                (repo / "receipt.json", criteria, "example.go", "outside the checkouts"),
                (folder / "receipt.json", env_criteria, "example.go", "environment files"),
                (folder / "receipt.json", criteria, "install/versions.env", "environment files"),
                (folder / ".env", criteria, "example.go", "environment files"),
            ):
                with self.subTest(receipt=receipt.name, criteria=supplied_criteria.name, path=path):
                    error = io.StringIO()
                    with contextlib.redirect_stderr(error), self.assertRaises(SystemExit):
                        runner.parse_args([*arguments, "--criteria", str(supplied_criteria),
                                           "--receipt", str(receipt), "--", path])
                    self.assertIn(expected, error.getvalue())


if __name__ == "__main__":
    unittest.main()
