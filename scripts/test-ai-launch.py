"""Offline guardrails for the launch wrapper. Never starts an external tool."""
import importlib
import json
import os
from subprocess import CompletedProcess
import unittest
from unittest.mock import patch

launch = importlib.import_module("ai-launch")


class LaunchTests(unittest.TestCase):
    def test_isolation(self):
        with patch.dict(os.environ, dict(BACKEND_URL="https://remote.invalid",
                                         KUBECONFIG="production", KUBECENTER_AI_SMOKE="dedicated-test-only",
                                         E2E_BACKEND_COMMAND="other", BASE_URL="https://remote.invalid",
                                         K8SCENTER_APP_ROOT="other", PORT="443"), clear=True):
            env = launch.ci_environment()
        self.assertEqual(env.pop("BACKEND_URL"), "http://127.0.0.1:8080")
        self.assertEqual(env.pop("BASE_URL"), "http://localhost:8000")
        self.assertFalse(set(env) - {"NO_PROXY", "no_proxy"})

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
