"""Offline guardrails for the launch wrapper. Never starts an external tool."""
import importlib
import json
import os
from subprocess import CompletedProcess
import unittest
from unittest.mock import patch

launch = importlib.import_module("ai-launch")


class LaunchTests(unittest.TestCase):
    @patch.object(launch, "run")
    def test_required_go_scenarios(self, run):
        env = dict(KUBECENTER_TEST_DATABASE_URL="postgresql://localhost/launch?sslmode=disable")
        scenarios = {"TestModelChoiceAPI", "TestModelAccessMigration/fresh",
                     "TestModelAccessMigration/populated", "TestModelAccessGovernance",
                     "TestAccessTransitionHomelab", "TestAIGatewayMatrix/lm-studio/success",
                     "TestAISharedGateway", "TestAIGatewayMatrix/litellm/success",
                     "TestAIOptionalGovernance"}
        passed = set(launch.REQUIRED) | scenarios | {
            "TestAILaunchClusters/TestAIRealAdmission", "TestAILaunchClusters/TestAICanaryScale"}
        for missing in [None, *sorted(scenarios)]:
            with self.subTest(missing=missing):
                run.return_value = "\n".join(json.dumps(dict(Action="pass", Test=name))
                                             for name in passed if name != missing)
                if missing:
                    with self.assertRaisesRegex(launch.Blocked, "required Go gate missing"):
                        launch.gates(env, {})
                else:
                    report = {}
                    launch.gates(env, report)
                    self.assertTrue(scenarios <= set(report["gates"]))

    @patch.object(launch, "run", side_effect=AssertionError("started build with missing spec"))
    def test_required_setup_and_navigation(self, _run):
        specs = list(launch.Path("e2e/tests").glob("ai-*.spec.ts"))
        for missing in ("ai-navigation.spec.ts", "ai-setup.spec.ts"):
            with self.subTest(missing=missing), patch.object(
                    launch.Path, "glob", return_value=[p for p in specs if p.name != missing]):
                with self.assertRaisesRegex(launch.Blocked, "AI specs missing"):
                    launch.browser({}, {}, launch.Path("/fixture"))

    def test_isolation(self):
        with patch.dict(os.environ, dict(BACKEND_URL="https://remote.invalid",
                                         KUBECONFIG="production", KUBECENTER_AI_SMOKE="dedicated-test-only",
                                         E2E_AI_RECORDING="other", E2E_BACKEND_COMMAND="other", BASE_URL="https://remote.invalid",
                                         K8SCENTER_APP_ROOT="other", PORT="443"), clear=True):
            env = launch.ci_environment()
        self.assertEqual(env.pop("BACKEND_URL"), "http://127.0.0.1:8080")
        self.assertEqual(env.pop("BASE_URL"), "http://localhost:8000")
        self.assertFalse(set(env) - {"NO_PROXY", "no_proxy"})

    def test_provider_address(self):
        self.assertIn("TestAIEndpointPolicy", launch.REQUIRED)
        self.assertEqual(launch.private_address("172.20.0.1"), "172.20.0.1")
        for ip in ("127.0.0.1", "::1", "169.254.169.254", "100.64.0.1", "192.0.2.1",
                   "0.0.0.0", "8.8.8.8", "localhost", "172.32.0.1"):
            with self.subTest(ip=ip), self.assertRaises((launch.Blocked, ValueError)):
                launch.private_address(ip)

    @patch.object(launch, "run_specs", return_value=1)
    @patch.object(launch, "run")
    @patch.object(launch, "recording_browser")
    def test_recording_run_is_separate(self, recording, _run, specs):
        env = dict(KUBECENTER_DATABASE_URL="postgresql://localhost/browser?sslmode=disable")
        report = {}
        launch.browser(env, report, launch.Path("/fixture"))
        self.assertEqual(specs.call_count, 2)
        for call in specs.call_args_list:
            self.assertNotIn("ai-real.spec.ts", call.args[2])
            self.assertNotIn("E2E_AI_RECORDING", call.args[0])
        recording.assert_called_once()
        enabled = recording.call_args.args[0]
        self.assertEqual(enabled["KUBECENTER_AI_WORKERENABLED"], "false")
        self.assertIn("/enabled?", enabled["KUBECENTER_DATABASE_URL"])

    @patch.object(launch.platform, "machine", return_value="aarch64")
    @patch.object(launch, "capture")
    def test_trial_status(self, capture, _machine):
        for status, code in [("passed", 0), ("failed", 1), ("inconclusive", 1), ("passed", 1)]:
            with self.subTest(status=status, code=code):
                report = {"revision": "a" * 40, "status": "inconclusive"}
                metrics = dict(version=1, profile="homelab-arm64-3x8gb", revision=report["revision"],
                               status=status, passed=status == "passed", on={"samples": 123})
                capture.return_value = CompletedProcess([], code, json.dumps(metrics).encode())
                if code:
                    with self.assertRaises(launch.Blocked):
                        launch.arm64(report)
                else:
                    launch.arm64(report)
                if code and status == "passed":
                    self.assertNotIn("trials", report)
                else:
                    self.assertEqual(report["status"], status)
                    self.assertEqual(report["trials"], metrics)


if __name__ == "__main__":
    unittest.main()
