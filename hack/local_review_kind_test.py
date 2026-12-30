"""Offline tests for the owner-operated review runner."""

import importlib.util
import contextlib
import errno
import hashlib
import io
import json
import os
from pathlib import Path
import re
import shutil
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


KIND_KUBECONFIG = """apiVersion: v1
kind: Config
clusters:
- cluster:
    certificate-authority-data: AAAA
    server: https://127.0.0.1:34567
  name: kind-drydock
users:
- name: kind-drydock
  user:
    client-certificate-data: BBBB
    client-key-data: CCCC
    exec: {command: /planted/plugin}
"""


def verified_tools(root, names=("kubectl", "helm", "kind")):
    """A .bin under ROOT with a stub per name and an install/binaries.sha256 that verifies them."""
    bindir = root / ".bin"
    bindir.mkdir(parents=True, exist_ok=True)
    lines = []
    for name in names:
        tool = bindir / name
        tool.write_text(f"#!/bin/sh\n# {name} fixture\n", encoding="ascii")
        tool.chmod(0o700)
        lines.append(f"{hashlib.sha256(tool.read_bytes()).hexdigest()}  {runner.platform_key()}/{name}  {'0' * 64}")
    (root / "install").mkdir(exist_ok=True)
    (root / "install" / "binaries.sha256").write_text("# the format of make tools\n" + "\n".join(lines) + "\n",
                                                      encoding="ascii")
    return bindir


@contextlib.contextmanager
def chart_checkout():
    """A git work tree with a tracked chart and .gitignore, the runner's ROOT set to it, and a host with the
    system git."""
    with tempfile.TemporaryDirectory() as temp:
        root = Path(temp).resolve() / "checkout"
        templates = root / "charts/drydock/templates"
        templates.mkdir(parents=True)
        (templates / "agents.yaml").write_text("kind: Agent\n", encoding="utf-8")
        (root / ".gitignore").write_text("*.private.yaml\n", encoding="utf-8")
        env = {"PATH": "/usr/bin:/bin", "HOME": temp, "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_CONFIG_NOSYSTEM": "1"}
        git = runner.fixed_tool("git", runner.SYSTEM_DIRS)
        for command in (["init", "-q"], ["add", "--", ".gitignore", "charts"]):
            subprocess.run([str(git), "-C", str(root), *command], env=env, check=True, capture_output=True)
        with patch.object(runner, "ROOT", root):
            yield root, SimpleNamespace(git=git, go_env=env, env=env, kubectl=["kubectl"])


class ChartFilesTest(unittest.TestCase):
    REFUSAL = (r"^charts/drydock holds files git does not track \(untracked or ignored\); helm would render them\. "
               r"Remove them or commit them:\n")

    def test_a_chart_file_git_does_not_track_is_refused_before_anything_is_rendered_built_or_applied(self):
        cases = (("untracked", "charts/drydock/templates/_aa.tpl"),
                 ("ignored", "charts/drydock/templates/x.private.yaml"))
        for name, path in cases:
            with self.subTest(name), chart_checkout() as (root, host):
                (root / path).write_text("synthetic fixture\n", encoding="utf-8")
                with patch.object(runner, "prepare_host", return_value=host), \
                        patch.object(runner, "run", wraps=runner.run) as call, \
                        patch.object(runner, "render") as render, \
                        patch.object(runner, "build_filter") as build, \
                        patch.object(runner.OwnedResources, "create") as create:
                    with self.assertRaisesRegex(runner.ReviewError, self.REFUSAL + re.escape(path) + r"\Z"):
                        runner.execute(SimpleNamespace(install_root=root, provider="standard"), root.parent)
                self.assertEqual([command.args[0][0] for command in call.call_args_list], [str(host.git)])
                render.assert_not_called()
                build.assert_not_called()
                create.assert_not_called()

    def test_a_linked_chart_directory_is_refused(self):
        for name in ("charts", "charts/drydock"):
            with self.subTest(name), chart_checkout() as (root, host):
                elsewhere = root.parent / "elsewhere"
                (root / name).rename(elsewhere)
                (root / name).symlink_to(elsewhere, target_is_directory=True)
                (root / "charts/drydock/templates/_aa.tpl").write_text("synthetic fixture\n", encoding="utf-8")
                with self.assertRaisesRegex(runner.ReviewError, rf"^{name} is a link; "):
                    runner.check_chart_files(host)

    def test_tracked_chart_files_and_files_outside_the_chart_are_accepted(self):
        def modify(root):
            (root / "charts/drydock/templates/agents.yaml").write_text("kind: AgentTemplate\n", encoding="utf-8")

        def outside(root):
            (root / "charts/_aa.tpl").write_text("synthetic fixture\n", encoding="utf-8")

        for name, change in (("unchanged", lambda _: None), ("a modified tracked file", modify),
                             ("an untracked file outside the chart", outside)):
            with self.subTest(name), chart_checkout() as (root, host):
                change(root)
                runner.check_chart_files(host)

    def test_a_configured_work_tree_does_not_move_the_check(self):
        with chart_checkout() as (root, host):
            elsewhere = root.parent / "elsewhere"
            elsewhere.mkdir()
            subprocess.run([str(host.git), "-C", str(root), "config", "core.worktree", str(elsewhere)], env=host.env,
                           check=True, capture_output=True)
            (root / "charts/drydock/templates/_aa.tpl").write_text("synthetic fixture\n", encoding="utf-8")
            with self.assertRaisesRegex(runner.ReviewError, self.REFUSAL):
                runner.check_chart_files(host)

    def test_a_checkout_git_cannot_list_is_refused(self):
        with chart_checkout() as (root, host):
            shutil.rmtree(root / ".git")
            with self.assertRaisesRegex(runner.ReviewError, "list the files of charts/drydock .* failed"):
                runner.check_chart_files(host)

    def test_git_runs_with_the_safe_options(self):
        host = SimpleNamespace(git=Path("/usr/bin/git"), go_env={"GOFLAGS": ""})
        with patch.object(runner, "ROOT", Path("/checkout")), \
                patch.object(runner, "run", return_value=result("")) as call:
            runner.check_chart_files(host)
        self.assertEqual(call.call_args.args[0], [
            "/usr/bin/git", "-c", "core.attributesFile=/dev/null", "-c", "core.excludesFile=/dev/null",
            "-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false", "-C", "/checkout",
            "--work-tree=/checkout", "ls-files", "-o", "-z", "--", "charts/drydock",
        ])
        self.assertEqual(call.call_args.kwargs["env"], {"GOFLAGS": ""})


class HostMachineryTest(unittest.TestCase):
    def test_bin_tools_must_be_the_verified_binaries(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            bindir = verified_tools(root)
            with patch.object(runner, "ROOT", root):
                self.assertEqual(runner.trusted_tool(bindir, "kubectl"), bindir / "kubectl")
                (bindir / "helm").write_text("#!/bin/sh\n# planted\n", encoding="ascii")
                with self.assertRaisesRegex(runner.ReviewError, "helm in .bin is not the verified binary"):
                    runner.trusted_tool(bindir, "helm")
                (bindir / "kind").unlink()
                (bindir / "kind").symlink_to(bindir / "kubectl")
                with self.assertRaisesRegex(runner.ReviewError, "not a plain executable file"):
                    runner.trusted_tool(bindir, "kind")
                with self.assertRaisesRegex(runner.ReviewError, "no hash for"):
                    runner.trusted_tool(bindir, "jq")

    def test_tools_come_from_fixed_directories_only(self):
        with tempfile.TemporaryDirectory() as temp:
            first, second = Path(temp) / "first", Path(temp) / "second"
            for directory in (first, second):
                directory.mkdir()
            (second / "go").write_text("#!/bin/sh\n", encoding="ascii")
            (second / "go").chmod(0o700)
            (first / "go").write_text("not executable\n", encoding="ascii")
            with patch.dict(os.environ, {"PATH": str(first)}):
                self.assertEqual(runner.fixed_tool("go", (str(first), str(second))), second / "go")
            with self.assertRaisesRegex(runner.ReviewError, "docker not found in"):
                runner.fixed_tool("docker", (str(first),))

    def test_kubeconfig_keeps_only_the_four_values_of_a_loopback_cluster(self):
        with tempfile.TemporaryDirectory() as temp:
            home = Path(temp)
            with patch.object(runner, "run", return_value=result(KIND_KUBECONFIG)) as call:
                config = runner.cluster_kubeconfig(Path("/bin/kind"), {"PATH": "/usr/bin"}, home)
            self.assertEqual(call.call_args.args[0], ["/bin/kind", "get", "kubeconfig", "--name", "drydock"])
            text = config.read_text(encoding="ascii")
            self.assertIn("server: https://127.0.0.1:34567\n", text)
            for value in ("AAAA", "BBBB", "CCCC"):
                self.assertIn(value, text)
            self.assertNotIn("exec", text)
            self.assertNotIn("planted", text)
            self.assertEqual(config.parent.stat().st_mode & 0o777, 0o700)
            for name, body in (
                ("remote server", KIND_KUBECONFIG.replace("127.0.0.1:34567", "203.0.113.7:6443")),
                ("second server", KIND_KUBECONFIG + "    server: https://127.0.0.1:1\n"),
                ("missing key", KIND_KUBECONFIG.replace("client-key-data", "client-key-file")),
            ):
                with self.subTest(name), tempfile.TemporaryDirectory() as other, \
                        patch.object(runner, "run", return_value=result(body)):
                    with self.assertRaisesRegex(runner.ReviewError, "exactly one https://127.0.0.1:PORT server"):
                        runner.cluster_kubeconfig(Path("/bin/kind"), {}, Path(other))

    def test_children_get_an_environment_built_from_nothing_of_the_callers(self):
        with tempfile.TemporaryDirectory() as temp:
            root, scratch = Path(temp).resolve() / "install", Path(temp).resolve() / "scratch"
            root.mkdir()
            scratch.mkdir()
            verified_tools(root)
            planted = {"SECRET_VALUE": "caller", "DRYDOCK_GATEWAY_TOKEN": "caller.token", "SSL_CERT_FILE": "/planted",
                       "GOFLAGS": "-toolexec=/planted", "KUBECONFIG": "/planted", "DOCKER_HOST": "tcp://planted:2376",
                       "PATH": f"{root / '.bin'}:/usr/bin"}
            with patch.object(runner, "ROOT", root), patch.dict(os.environ, planted), \
                    patch.object(runner, "docker_settings", return_value={"DOCKER_HOST": "unix:///var/run/docker.sock",
                                                                          "DOCKER_CONFIG": str(scratch / "home/docker")}), \
                    patch.object(runner, "run", return_value=result(KIND_KUBECONFIG)), \
                    patch.object(runner, "fixed_tool", side_effect=lambda name, dirs: Path(dirs[0]) / name):
                host = runner.prepare_host(root, scratch, "/private/tmp")
            for env in (host.env, host.go_env, host.client_env):
                for name, value in planted.items():
                    self.assertNotEqual(env.get(name), value, f"the caller's {name} reached a child")
                for name in ("SECRET_VALUE", "DRYDOCK_GATEWAY_TOKEN", "SSL_CERT_FILE"):
                    self.assertNotIn(name, env)
                self.assertNotIn(str(root / ".bin"), env["PATH"])
                self.assertEqual(env["HOME"], str(scratch / "home"))
                self.assertEqual(env["TMPDIR"], "/private/tmp")
            self.assertEqual(host.env["KUBECONFIG"], str(scratch / "home/kube/config"))
            self.assertEqual(host.env["DOCKER_HOST"], "unix:///var/run/docker.sock")
            self.assertEqual((host.go_env["GOFLAGS"], host.go_env["GOWORK"], host.go_env["GOENV"],
                              host.go_env["GOTOOLCHAIN"]), ("", "off", "off", "local"))
            self.assertEqual(set(host.client_env), {"PATH", "HOME", "LANG", "LC_ALL", "TMPDIR", "GIT_CONFIG_NOSYSTEM",
                                                    "GIT_CONFIG_GLOBAL", "KUBERC"})
            for env in (host.env, host.go_env, host.client_env):
                self.assertEqual((env["GIT_CONFIG_GLOBAL"], env["GIT_CONFIG_NOSYSTEM"], env["KUBERC"]), ("/dev/null", "1", "off"))
            self.assertEqual(host.client_env["PATH"], "/usr/bin:/bin:/usr/sbin:/sbin")
            self.assertEqual(host.kubectl, [str(root / ".bin/kubectl"), "--kubeconfig",
                                            str(scratch / "home/kube/config"), "--request-timeout=15s"])

    def test_go_builds_only_files_git_tracks(self):
        with tempfile.TemporaryDirectory() as temp:
            root = Path(temp).resolve()
            host = SimpleNamespace(go=Path("/usr/local/go/bin/go"), git=Path("/usr/bin/git"), go_env={"GOFLAGS": ""})
            listing = f"{root}/cmd/pr-review\n/home/user/go/pkg/mod/example.com/dep@v1\n{root}/internal/gatewayreview\n"
            with patch.object(runner, "ROOT", root), \
                    patch.object(runner, "run", side_effect=[result(listing), result("")]) as call:
                runner.check_build_files(host, ("./cmd/pr-review",), extra=("images/x/Dockerfile",))
            git = call.call_args_list[1].args[0]
            self.assertEqual(git[0], "/usr/bin/git")
            self.assertIn("core.hooksPath=/dev/null", git)
            self.assertEqual(git[-6:], ["--", "go.mod", "go.sum", "images/x/Dockerfile", "cmd/pr-review",
                                        "internal/gatewayreview"])
            self.assertNotIn("--exclude-standard", git, "ignored files are refused too")
            with patch.object(runner, "ROOT", root), \
                    patch.object(runner, "run", side_effect=[result(listing), result("cmd/pr-review/zz.go\0")]):
                with self.assertRaisesRegex(runner.ReviewError, "files git does not track.*cmd/pr-review/zz.go"):
                    runner.check_build_files(host, ("./cmd/pr-review",))
            with patch.object(runner, "ROOT", root), \
                    patch.object(runner, "run", side_effect=[result("/elsewhere/pkg\n")]):
                with self.assertRaisesRegex(runner.ReviewError, "no package of this repository"):
                    runner.check_build_files(host, ("./cmd/pr-review",))


class LocalReviewTest(unittest.TestCase):
    def test_edge_includes_the_gateway_deny_all_policy(self):
        def obj(kind, name, **extra):
            return {"apiVersion": "v1", "kind": kind, "metadata": {"namespace": "kagent", "name": name}, **extra}

        rendered = [obj("ServiceAccount", "orchestration-filter"), obj("ClusterRole", "drydock-orchestration-tokenreview"),
                    obj("ClusterRoleBinding", "drydock-orchestration-tokenreview"),
                    obj("NetworkPolicy", "orchestration-filter"), obj("Deployment", "orchestration-filter"),
                    obj("Service", "orchestration-filter"), obj("AgentgatewayParameters", "orchestration"),
                    obj("Gateway", "orchestration"), obj("HTTPRoute", "orchestration"),
                    obj("NetworkPolicy", "orchestration-gateway", spec={"podSelector": {"matchLabels": {
                        "gateway.networking.k8s.io/gateway-name": "orchestration"}}, "ingress": []})]
        with patch.object(runner, "render", return_value=rendered) as render:
            objects = runner.edge_objects(None, [], "review-fixture", 18443, "image", {})
        self.assertIn("orchestration/networkpolicy-gateway.yaml", render.call_args.args[3])
        self.assertEqual(len(objects), 11)
        gateway_policy = next(o for o in objects if o["metadata"]["name"] == "review-fixture-gateway")
        self.assertEqual(gateway_policy["spec"]["podSelector"]["matchLabels"],
                         {"gateway.networking.k8s.io/gateway-name": "review-fixture-edge"})
        self.assertEqual(gateway_policy["spec"]["ingress"], [])
        # The per-run controller policy admits only this run's filter, on the controller's TCP 8083
        # (AGENTS.md: every NetworkPolicy names its peers and ports).
        controller_policy = next(o for o in objects if o["metadata"]["name"] == "review-fixture-controller")
        self.assertEqual(controller_policy["kind"], "NetworkPolicy")
        self.assertEqual(controller_policy["metadata"]["namespace"], "kagent")
        self.assertEqual(controller_policy["spec"], {
            "podSelector": {"matchLabels": {"app.kubernetes.io/name": "kagent",
                                            "app.kubernetes.io/component": "controller"}},
            "policyTypes": ["Ingress"],
            "ingress": [{"from": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "review-fixture-filter"}}}],
                         "ports": [{"protocol": "TCP", "port": 8083}]}],
        })
        for missing in (rendered[:-1], rendered + [obj("NetworkPolicy", "extra")]):
            with self.subTest(count=len(missing)), patch.object(runner, "render", return_value=missing):
                with self.assertRaisesRegex(runner.ReviewError, "expected private edge resources"):
                    runner.edge_objects(None, [], "review-fixture", 18443, "image", {})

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

        openssl = str(runner.fixed_tool("openssl", runner.SYSTEM_DIRS))
        with tempfile.TemporaryDirectory() as temp, patch.object(runner, "run", side_effect=command) as call:
            folder = Path(temp)
            ca, secret = runner.make_tls(["kubectl"], openssl, folder, "fixture", {"PATH": "/usr/bin:/bin"})
            self.assertEqual({c.args[0][0] for c in call.call_args_list}, {openssl, "kubectl"},
                             "openssl from the system directories")
            leaf = folder / "leaf.pem"
            self.assertEqual(secret["kind"], "Secret")
            execute([openssl, "verify", "-purpose", "sslserver", "-CAfile", str(ca), str(leaf)], "verify fixture CA")
            cert = execute([openssl, "x509", "-in", str(leaf), "-noout", "-text"], "read fixture certificate")
            self.assertIn("DNS:localhost", cert.stdout)
            self.assertFalse((folder / "ca.key").exists())
            self.assertFalse((folder / "leaf.key").exists())

    @staticmethod
    def review_objects():
        definition = {"kind": "AgentTemplate", "metadata": {"name": "review"},
                      "spec": {"modelConfig": {"name": "claude-opus-5-6"}, "systemPrompt": "Review."}}
        review = {"kind": "Agent", "metadata": {"name": "review"},
                  "spec": {"template": {"ref": {"name": "review"}}, "harnessRef": {"name": "kagent-default"}}}
        return review, definition

    def ensure_reviewer(self, provider, objects, existing):
        """Runs ensure_reviewer with the rendered objects and the cluster's existing review objects."""
        preparer = Mock(return_value=({"kind": "Harness"}, {"kind": "ModelConfig"}))
        owned = Mock()
        reads = []

        def get(_kubectl, resource, *_args, **_kwargs):
            reads.append(resource)
            return existing.get(resource)

        with patch.dict(sys.modules, {"local_review_subscription": SimpleNamespace(prepare=preparer)}), \
                patch.object(runner, "render", return_value=objects), \
                patch.object(runner, "get", side_effect=get), patch.object(runner, "run") as wait:
            runner.ensure_reviewer(None, ["kubectl"], owned, provider, "test", {"PATH": "/usr/bin"},
                                   docker=Path("/usr/local/bin/docker"))
        return owned, wait, preparer, reads

    def test_subscription_requires_egress_applied_as_well_as_agent_ready(self):
        review, definition = self.review_objects()
        owned, wait, preparer, _ = self.ensure_reviewer("subscription", [review, definition], {})
        self.assertEqual(preparer.call_args.kwargs, {"env": {"PATH": "/usr/bin"}, "docker": Path("/usr/local/bin/docker")})
        self.assertEqual([call.args[0]["kind"] for call in owned.create.call_args_list],
                         ["Harness", "ModelConfig", "AgentTemplate", "Agent"])
        self.assertEqual(review["spec"]["egressPolicyRefs"], [{"name": "claude-subscription"}])
        self.assertEqual(review["spec"]["harnessRef"], {"name": "test-harness"})
        self.assertEqual(definition["spec"]["modelConfig"], {"name": "test-harness"}, "the model is set on the template")
        self.assertEqual(review["spec"]["template"], {"ref": {"name": "review"}}, "the Agent defines nothing inline")
        self.assertEqual([call.args[0][4] for call in wait.call_args_list], [
            "--for=condition=Ready", "--for=condition=EgressPoliciesApplied",
        ])

    def test_an_agent_template_is_created_and_cleaned_up_by_its_own_path(self):
        template = {"apiVersion": "api.kagent.dev/v1alpha3", "kind": "AgentTemplate",
                    "metadata": {"name": "review", "namespace": "kagent"}}
        attempt = runner.creation_target(template)
        self.assertEqual(attempt.path, "/apis/api.kagent.dev/v1alpha3/namespaces/kagent/agenttemplates/review")
        self.assertEqual(attempt.lookup, ("-n", "kagent", "get", "agenttemplates.api.kagent.dev", "review"))
        with self.assertRaises(runner.ReviewError):
            runner.creation_target({**template, "metadata": {"name": "review", "namespace": "other"}})

    def test_live_review_creates_the_template_before_the_agent(self):
        review, definition = self.review_objects()
        owned, wait, preparer, reads = self.ensure_reviewer("live", [review, definition], {})
        self.assertEqual([call.args[0]["kind"] for call in owned.create.call_args_list], ["AgentTemplate", "Agent"])
        self.assertEqual(definition["spec"]["modelConfig"], {"name": "claude-opus-5-6"})
        self.assertEqual(sorted(reads), ["agents.api.kagent.dev/review", "agenttemplates.api.kagent.dev/review"])
        preparer.assert_not_called()
        self.assertEqual([call.args[0][4] for call in wait.call_args_list], ["--for=condition=Ready"])

    def test_existing_matching_review_objects_are_reused(self):
        review, definition = self.review_objects()
        existing = {"agents.api.kagent.dev/review": {"spec": dict(review["spec"])},
                    "agenttemplates.api.kagent.dev/review": {"spec": dict(definition["spec"])}}
        owned, _, _, _ = self.ensure_reviewer("live", [review, definition], existing)
        owned.create.assert_not_called()

    def test_review_objects_that_do_not_fit_are_refused(self):
        review, definition = self.review_objects()
        stale = {"spec": {"modelConfig": {"name": "other"}, "systemPrompt": "Review."}}
        inline = {**review, "spec": {"template": {"inline": {"modelConfig": {"name": "x"}}}}}
        agent_only = {"agents.api.kagent.dev/review": {"spec": dict(review["spec"])}}
        template_only = {"agenttemplates.api.kagent.dev/review": {"spec": dict(definition["spec"])}}
        both = {**agent_only, "agenttemplates.api.kagent.dev/review": stale}
        cases = {
            "no template rendered": ("live", [review], {}),
            "no Agent rendered": ("live", [definition], {}),
            "an Agent that defines its behaviour inline": ("live", [inline, definition], {}),
            "an existing Agent with no template": ("live", [review, definition], agent_only),
            "a template with no Agent": ("live", [review, definition], template_only),
            "an existing template that differs": ("live", [review, definition], both),
            "a subscription run over an existing template": ("subscription", [review, definition], template_only),
            "a subscription run over an existing Agent": ("subscription", [review, definition], agent_only),
        }
        for name, (provider, objects, existing) in cases.items():
            with self.subTest(name):
                with self.assertRaises(runner.ReviewError):
                    self.ensure_reviewer(provider, [dict(obj) for obj in objects], existing)

    @staticmethod
    def level_objects():
        """The review objects of a persona that states a level, with the ModelConfig the chart renders for it."""
        review, definition = LocalReviewTest.review_objects()
        definition["spec"]["modelConfig"] = {"name": "claude-opus-5-6.high"}
        model = {"kind": "ModelConfig", "metadata": {"name": "claude-opus-5-6.high"},
                 "spec": {"provider": "OpenAI", "model": "claude-opus-5-6",
                          "openAI": {"baseUrl": runner.GATEWAY_BASE, "reasoningEffort": "high", "maxTokens": 32000}}}
        return review, definition, model

    @staticmethod
    def with_limit(spec, limit):
        """The ModelConfig spec with that output limit, or with none."""
        openai = {key: item for key, item in spec["openAI"].items() if key != "maxTokens"}
        return {**spec, "openAI": openai if limit is None else {**openai, "maxTokens": limit}}

    def test_a_review_at_a_level_creates_its_model_config_first(self):
        review, definition, model = self.level_objects()
        owned, _, _, reads = self.ensure_reviewer("live", [review, definition, model], {})
        self.assertEqual([call.args[0]["kind"] for call in owned.create.call_args_list],
                         ["ModelConfig", "AgentTemplate", "Agent"])
        self.assertIn("modelconfigs.api.kagent.dev/claude-opus-5-6.high", reads)

    def test_an_installed_model_config_at_the_level_is_reused(self):
        review, definition, model = self.level_objects()
        stored = {"spec": {**model["spec"], "stream": True,
                           "openAI": {**model["spec"]["openAI"], "apiFormat": "ChatCompletions"}}}
        existing = {"modelconfigs.api.kagent.dev/claude-opus-5-6.high": stored}
        owned, _, _, _ = self.ensure_reviewer("live", [review, definition, model], existing)
        self.assertEqual([call.args[0]["kind"] for call in owned.create.call_args_list], ["AgentTemplate", "Agent"])

    def test_an_installed_model_config_at_the_level_may_hold_any_output_limit(self):
        for name, limit in (("another", 64000), ("none", None), ("the default", 32000)):
            with self.subTest(name):
                review, definition, model = self.level_objects()
                existing = {"modelconfigs.api.kagent.dev/claude-opus-5-6.high":
                            {"spec": self.with_limit(model["spec"], limit)}}
                owned, _, _, _ = self.ensure_reviewer("live", [review, definition, model], existing)
                self.assertEqual([call.args[0]["kind"] for call in owned.create.call_args_list],
                                 ["AgentTemplate", "Agent"])

    def test_a_created_model_config_at_the_level_takes_the_live_output_limit(self):
        # The live ModelConfig without the level, by its limit; None for the whole object when there is none.
        cases = (("its limit", {"limit": 64000}, 64000), ("it states none", {"limit": None}, None),
                 ("it is missing", None, 32000))
        for name, live, expected in cases:
            with self.subTest(name):
                review, definition, model = self.level_objects()
                existing = {}
                if live is not None:
                    spec = self.with_limit(model["spec"], live["limit"])
                    del spec["openAI"]["reasoningEffort"]
                    existing["modelconfigs.api.kagent.dev/claude-opus-5-6"] = {"spec": spec}
                wanted = self.with_limit(model["spec"], expected)
                owned, _, _, _ = self.ensure_reviewer("live", [review, definition, model], existing)
                created = owned.create.call_args_list[0].args[0]
                self.assertEqual(created["metadata"]["name"], "claude-opus-5-6.high")
                self.assertEqual(created["spec"], wanted)

    def test_a_model_config_at_the_level_that_does_not_fit_is_refused(self):
        review, definition, model = self.level_objects()
        limited = self.with_limit(model["spec"], 64000)
        provider = {"spec": {**limited, "provider": "Anthropic"}}
        backend = {"spec": {**limited, "model": "claude-sonnet-5-5"}}
        other = {"spec": {**model["spec"], "openAI": {**model["spec"]["openAI"], "reasoningEffort": "low"}}}
        unset = {"spec": {**model["spec"], "openAI": {"baseUrl": runner.GATEWAY_BASE}}}
        elsewhere = {"spec": {**model["spec"], "openAI": {"baseUrl": "https://example.invalid", "reasoningEffort": "high"}}}
        cases = {
            "another provider": ([review, definition, model],
                                 {"modelconfigs.api.kagent.dev/claude-opus-5-6.high": provider}),
            "another model": ([review, definition, model],
                              {"modelconfigs.api.kagent.dev/claude-opus-5-6.high": backend}),
            "another level": ([review, definition, model], {"modelconfigs.api.kagent.dev/claude-opus-5-6.high": other}),
            "no level": ([review, definition, model], {"modelconfigs.api.kagent.dev/claude-opus-5-6.high": unset}),
            "another endpoint": ([review, definition, model],
                                 {"modelconfigs.api.kagent.dev/claude-opus-5-6.high": elsewhere}),
            "none rendered and none installed": ([review, definition], {}),
        }
        for name, (objects, existing) in cases.items():
            with self.subTest(name):
                with self.assertRaises(runner.ReviewError):
                    self.ensure_reviewer("live", objects, existing)

    def test_a_subscription_review_needs_no_model_config_of_the_level(self):
        review, definition, model = self.level_objects()
        owned, _, _, reads = self.ensure_reviewer("subscription", [review, definition, model], {})
        self.assertEqual([call.args[0]["kind"] for call in owned.create.call_args_list],
                         ["Harness", "ModelConfig", "AgentTemplate", "Agent"])
        self.assertNotIn("modelconfigs.api.kagent.dev/claude-opus-5-6.high", reads)

    def test_review_recovers_same_receipt_then_verifies_mcp(self):
        with tempfile.TemporaryDirectory() as temp:
            receipt = Path(temp) / "receipt.json"
            args = SimpleNamespace(receipt=receipt, repo=temp, base="a" * 40, head="b" * 40,
                                   criteria="criteria.txt", paths=["file.go"], timeout=10)
            client_env = {"DRYDOCK_GATEWAY_ACCEPTANCE_ID": CORRELATION, "DRYDOCK_GATEWAY_CA": "/scratch/ca.pem"}
            commands = []

            def request(argv, _operation, **kwargs):
                commands.append(argv[1])
                self.assertEqual(kwargs["env"], client_env)
                self.assertEqual(kwargs["stdin"], "owner.token.fixture\n", "the bearer is on stdin")
                self.assertNotIn("owner.token.fixture", " ".join([*argv, *kwargs["env"].values()]))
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
                saved = runner.run_review(Path("/pr-review"), args, client_env, "owner.token.fixture")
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
                    runner.run_review(Path("/pr-review"), args, {}, "owner.token.fixture")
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
            host = SimpleNamespace(env={"PATH": "/usr/bin"}, docker=Path("/usr/local/bin/docker"),
                                   kind=root / ".bin/kind")
            with patch.object(runner, "ROOT", root), patch.object(runner, "run", return_value=result()) as call:
                image = runner.build_filter(host, scratch)
                image_again = runner.build_filter(host, scratch)
            self.assertRegex(image, r"^drydock/orchestration-filter:local-[0-9a-f]{24}$")
            self.assertEqual(image, image_again)
            context = scratch / "filter-context"
            self.assertEqual({str(path.relative_to(context)) for path in context.rglob("*") if path.is_file()}, expected)
            self.assertEqual(call.call_args_list[0].args[0][:2], ["/usr/local/bin/docker", "build"])
            self.assertEqual(call.call_args_list[1].args[0][0], str(root / ".bin/kind"))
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
