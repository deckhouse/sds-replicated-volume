import json
import os
import pathlib
import subprocess
import tempfile
import unittest


PROBE = pathlib.Path(__file__).resolve().parents[1] / "liveness.sh"


class LinstorLivenessTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = pathlib.Path(self.tmp.name)
        self.log = self.root / "calls"
        self.mock("cat", '''if [ "$1" = /var/run/secrets/kubernetes.io/serviceaccount/token ]; then printf token; else /bin/cat "$@"; fi''')
        self.mock("curl", '''case "$*" in *localhost:9999*) exit "${MOCK_LOCAL_STATUS:-0}";; esac
/bin/cat >/dev/null
[ "${MOCK_API_STATUS:-0}" = 0 ] || exit "$MOCK_API_STATUS"
printf '%s' "$MOCK_LEASE_JSON"''')
        self.mock("linstor", '''printf '%s\\n' "$*" >> "$MOCK_CALL_LOG"
[ "${MOCK_LINSTOR_HANG:-0}" = 0 ] || exec sleep 30
[ "${MOCK_LINSTOR_STATUS:-0}" = 0 ] || exit "$MOCK_LINSTOR_STATUS"
case "$*" in *storage-pool*) printf '%s' "$MOCK_POOLS_JSON";; *) printf '%s' "$MOCK_NODES_JSON";; esac''')
        self.env = {
            "PATH": f"{self.root}:/usr/bin:/bin",
            "K8S_AWAIT_ELECTION_IDENTITY": "pod-a",
            "K8S_AWAIT_ELECTION_LOCK_NAMESPACE": "test-ns",
            "K8S_AWAIT_ELECTION_LOCK_NAME": "linstor",
            "KUBERNETES_SERVICE_HOST": "127.0.0.1",
            "KUBERNETES_SERVICE_PORT": "443",
            "MOCK_LEASE_JSON": json.dumps({"spec": {"holderIdentity": "pod-a"}}),
            "MOCK_NODES_JSON": json.dumps([[{"name": "node-a", "type": "SATELLITE", "connection_status": "ONLINE"}]]),
            "MOCK_POOLS_JSON": json.dumps([[{"reports": []}]]),
            "MOCK_CALL_LOG": str(self.log),
        }

    def mock(self, name, content):
        path = self.root / name
        path.write_text("#!/bin/sh\n" + content + "\n")
        path.chmod(0o700)

    def run_probe(self, **overrides):
        env = os.environ.copy()
        env.update(self.env)
        env.update(overrides)
        return subprocess.run(["/bin/sh", str(PROBE)], env=env, capture_output=True, text=True, timeout=5)

    def test_follower_skips_shared_linstor(self):
        result = self.run_probe(MOCK_LEASE_JSON=json.dumps({"spec": {"holderIdentity": "pod-b"}}), MOCK_LINSTOR_HANG="1")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertFalse(self.log.exists())

    def test_unavailable_or_invalid_lease_keeps_local_probe(self):
        for overrides in ({"MOCK_API_STATUS": "22"}, {"MOCK_LEASE_JSON": "{}"}):
            with self.subTest(overrides=overrides):
                result = self.run_probe(**overrides)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertFalse(self.log.exists())

    def test_failed_local_election_probe_fails(self):
        result = self.run_probe(MOCK_LOCAL_STATUS="1")
        self.assertEqual(result.returncode, 1, result.stderr)
        self.assertFalse(self.log.exists())

    def test_leader_checks_nodes_and_storage_pools(self):
        result = self.run_probe()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.log.read_text().splitlines()), 2)

    def test_starting_leader_passes_while_api_is_unavailable(self):
        for overrides in ({"MOCK_LINSTOR_STATUS": "1"}, {"MOCK_NODES_JSON": "invalid"}, {"MOCK_NODES_JSON": ""}):
            with self.subTest(overrides=overrides):
                result = self.run_probe(**overrides)
                self.assertEqual(result.returncode, 0, result.stderr)

    def test_slow_leader_api_passes_within_probe_timeout(self):
        result = self.run_probe(MOCK_LINSTOR_HANG="1", LINSTOR_REQUEST_TIMEOUT_SECONDS="1")
        self.assertEqual(result.returncode, 0, result.stderr)

    def test_leader_rejects_disconnected_satellite(self):
        pools = json.dumps([[{"reports": [{"message": "No active connection to satellite"}]}]])
        result = self.run_probe(MOCK_POOLS_JSON=pools)
        self.assertEqual(result.returncode, 1, result.stderr)

    def test_no_online_satellites_skips_pool_check(self):
        result = self.run_probe(MOCK_NODES_JSON="[[]]")
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(len(self.log.read_text().splitlines()), 1)


if __name__ == "__main__":
    unittest.main()
