"""Run with python -B helm/pvc-discovery/test_controller.py."""
from copy import deepcopy
from unittest import TestCase, main
from unittest.mock import Mock

from controller import APP, LABEL, plan, reconcile


class DiscoveryTest(TestCase):
    def setUp(self):
        self.config = {"image": "scanner", "script": "scan()", "manual": [], "drain": False}
        self.claim = {
            "metadata": {"namespace": "new", "name": "data", "uid": "claim-id"},
            "spec": {"volumeName": "pv", "accessModes": ["ReadWriteOnce"]},
            "status": {"phase": "Bound"},
        }
        self.pod = {
            "metadata": {"namespace": "new", "name": "db", "uid": "pod-id"},
            "spec": {
                "nodeName": "node-a",
                "volumes": [{"name": "store", "persistentVolumeClaim": {"claimName": "data"}}],
                "containers": [{"name": "db", "volumeMounts": [{"name": "store"}]}],
            },
            "status": {"phase": "Running", "containerStatuses": [{
                "name": "db", "state": {"running": {}}, "user": {"linux": {"uid": 26, "gid": 27}},
            }]},
        }

    def changes(self, *pods):
        return list(plan([self.claim], pods, self.config))

    def existing(self):
        [(verb, _, obj)] = self.changes(self.pod)
        self.assertEqual(verb, "POST")
        obj["metadata"]["uid"] = "scanner-id"
        obj["status"] = {"phase": "Running", "containerStatuses": [
            {"name": "collector", "state": {"running": {}}}]}
        obj["spec"]["nodeName"] = "node-a"
        return obj

    def test_first_use_and_duplicate_replicas(self):
        self.assertEqual(self.changes(), [])
        obj = self.existing()
        spec, meta = obj["spec"], obj["metadata"]
        self.assertEqual(meta["labels"][LABEL], APP)
        self.assertEqual(meta["ownerReferences"][0]["uid"], "pod-id")
        self.assertEqual(meta["annotations"], {"kc-pvc-claim": "data", "kc-pvc-volume": "pv"})
        self.assertFalse(spec["automountServiceAccountToken"])
        self.assertEqual(spec["securityContext"]["runAsUser"], 26)
        self.assertEqual(spec["securityContext"]["runAsGroup"], 27)
        self.assertEqual(spec["volumes"][0]["persistentVolumeClaim"], {"claimName": "data", "readOnly": True})
        self.assertEqual(spec["containers"][0]["volumeMounts"][0]["recursiveReadOnly"], "Enabled")
        replica = deepcopy(self.pod)
        replica["metadata"].update(name="replica", uid="another-id")
        self.assertEqual(len(self.changes(self.pod, replica)), 1)
        self.assertEqual(self.changes(replica, obj, self.pod), [])

    def test_loss_and_replacement_of_owner(self):
        obj = self.existing()
        deletion = [("DELETE", ("new", "kc-pvc-auto-claim-id"), {"preconditions": {"uid": "scanner-id"}})]
        self.assertEqual(self.changes(obj), deletion)
        self.pod["metadata"]["uid"] = "replacement"
        self.pod["spec"]["nodeName"] = "node-b"
        self.assertEqual(self.changes(obj, self.pod), deletion)
        obj["metadata"]["deletionTimestamp"] = "now"
        self.assertEqual(self.changes(obj, self.pod), [])
        affinity = self.changes(self.pod)[0][2]["spec"]["affinity"]["nodeAffinity"]
        terms = affinity["requiredDuringSchedulingIgnoredDuringExecution"]["nodeSelectorTerms"]
        self.assertEqual(terms[0]["matchFields"][0]["values"], ["node-b"])

    def test_only_running_consumers_in_claim_namespace(self):
        for phase in ["Pending", "Succeeded", "Failed"]:
            self.pod["status"]["phase"] = phase
            self.assertEqual(self.changes(self.pod), [])
        self.pod["status"]["phase"] = "Running"
        self.pod["metadata"]["namespace"] = "other"
        self.assertEqual(self.changes(self.pod), [])
        self.pod["metadata"]["namespace"] = "new"
        self.pod["spec"]["containers"][0]["volumeMounts"] = []
        self.assertEqual(self.changes(self.pod), [])

    def test_excluded_claims(self):
        original = self.claim
        for changes in [{"spec": {"volumeMode": "Block"}}, {"spec": {"accessModes": ["ReadWriteOncePod"]}},
                        {"status": {"phase": "Pending"}}, {"metadata": {"deletionTimestamp": "now"}}]:
            self.claim = deepcopy(original)
            for key, patch in changes.items():
                self.claim[key].update(patch)
            self.assertEqual(self.changes(self.pod), [])

    def test_manual_claim_and_recreated_name(self):
        self.config["manual"] = ["claim-id"]
        self.assertEqual(self.changes(self.pod), [])
        self.claim["metadata"]["uid"] = "other-id"
        self.assertEqual(self.changes(self.pod)[0][1], ("new", "kc-pvc-auto-other-id"))
        manual = deepcopy(self.pod)
        manual["spec"]["containers"][0]["command"] = ["python3", "-I", "-B", "/app/collector.py"]
        self.assertEqual(self.changes(manual, self.pod), [])

    def test_nonroot_fallback_and_drain(self):
        self.pod["status"]["containerStatuses"][0]["user"]["linux"] = {"uid": 0, "gid": 0}
        obj = self.existing()
        self.assertEqual(obj["spec"]["securityContext"]["runAsUser"], 65532)
        self.assertEqual(obj["spec"]["securityContext"]["runAsGroup"], 65532)
        self.config["drain"] = True
        self.assertEqual(self.changes(obj, self.pod)[0][0], "DELETE")
        self.assertEqual(self.changes(self.pod), [])

    def test_incomplete_list_never_triggers_writes(self):
        def partial():
            yield self.existing()
            raise OSError("lost connection")
        api = Mock()
        api.items.side_effect = [[self.claim], partial()]
        with self.assertRaises(OSError):
            reconcile(api, self.config)
        api.request.assert_not_called()


if __name__ == "__main__":
    main()
