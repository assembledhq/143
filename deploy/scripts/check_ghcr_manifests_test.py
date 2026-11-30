"""Exercise registry admission and SSH framing with synthetic credentials."""

import base64
import http.client
import io
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import Mock, call, patch

PROBE_PATH = Path(__file__).with_name("check-ghcr-manifests.py")
SSH_PROBE_PATH = Path(__file__).with_name("deploy-ghcr-check.sh")
PROBE = runpy.run_path(str(PROBE_PATH))
SHA = "0123456789abcdef0123456789abcdef01234567"
USERNAME = "synthetic-actor[bot]"
TOKEN = "synthetic-'token $()"
CREDENTIALS = f"{USERNAME}\n{TOKEN}\n".encode()
TOKEN_RESPONSE = b'{"token":"synthetic-bearer"}'


def response(status=200, body=b""):
    result = Mock(status=status)
    result.__enter__ = Mock(return_value=result)
    result.__exit__ = Mock(return_value=False)
    result.read.return_value = body
    return result


class GHCRManifestProbeTest(unittest.TestCase):
    def test_exact_manifest_requests_include_only_read_scopes(self):
        cases = {
            "app": ("143-server", "143-frontend"),
            "worker": ("143-server", "143-sandbox"),
        }
        for role, images in cases.items():
            with self.subTest(role=role):
                connection = Mock()
                connection.getresponse.side_effect = [
                    response(body=TOKEN_RESPONSE), response(),
                    response(body=TOKEN_RESPONSE), response(),
                ]
                basic = base64.b64encode(f"{USERNAME}:{TOKEN}".encode()).decode("ascii")
                expected = []
                for image in images:
                    expected.extend([
                        call("GET", f"/token?service=ghcr.io&scope=repository%3Aassembledhq%2F{image}%3Apull",
                             headers={"Accept": "application/json", "Authorization": f"Basic {basic}"}),
                        call("HEAD", f"/v2/assembledhq/{image}/manifests/{SHA}",
                             headers={"Accept": PROBE["MANIFEST_TYPES"], "Authorization": "Bearer synthetic-bearer"}),
                    ])
                with patch("http.client.HTTPSConnection", return_value=connection) as connect:
                    self.assertEqual(PROBE["main"]([role, SHA], io.BytesIO(CREDENTIALS)), 0)
                self.assertEqual(connect.call_args_list, [call("ghcr.io", timeout=8)] * 4)
                self.assertEqual(connection.request.call_args_list, expected)
                self.assertEqual(connection.close.call_count, 4)

    def test_registry_failures_use_bounded_status_codes(self):
        cases = [
            ("credential refused", [response(401)], 41),
            ("token lacks package access", [response(body=TOKEN_RESPONSE), response(403)], 41),
            ("release missing", [response(body=TOKEN_RESPONSE), response(404)], 42),
            ("token endpoint missing", [response(404)], 43),
            ("registry unavailable", [response(503)], 43),
            ("redirect is refused", [response(302)], 43),
            ("malformed response", [response(body=b"not JSON")], 43),
            ("non-object token response", [response(body=b"[]")], 43),
            ("invalid bearer", [response(body=b'{"token":"a b"}')], 43),
            ("oversized response", [response(body=b"x" * 65537)], 43),
            ("network error", [TimeoutError("private endpoint")], 43),
            ("invalid HTTP", [http.client.BadStatusLine("private details")], 43),
        ]
        for name, responses, status in cases:
            with self.subTest(name=name):
                connection = Mock()
                connection.getresponse.side_effect = responses
                with patch("http.client.HTTPSConnection", return_value=connection):
                    self.assertEqual(PROBE["main"](["app", SHA], io.BytesIO(CREDENTIALS)), status)
                self.assertEqual(connection.request.call_count, len(responses))

    def test_invalid_input_never_contacts_registry(self):
        cases = [
            (["db", SHA], CREDENTIALS),
            (["app", "latest"], CREDENTIALS),
            (["app", SHA.upper()], CREDENTIALS),
            (["app", SHA], b"test-actor\n"),
            (["app", SHA], b"test-actor\n\n"),
            (["app", SHA], b"test-actor\ninvalid\rtoken\n"),
            (["app", SHA], b"test:actor\nsynthetic-token\n"),
        ]
        for args, credentials in cases:
            with self.subTest(args=args, credentials=credentials):
                with patch("http.client.HTTPSConnection") as connect:
                    self.assertEqual(PROBE["main"](args, io.BytesIO(credentials)), 40)
                connect.assert_not_called()


class GHCRManifestSSHTest(unittest.TestCase):
    def test_ssh_transport_framing_and_exit_status(self):
        with tempfile.TemporaryDirectory() as directory:
            ssh = Path(directory) / "ssh"
            ssh.write_text(f"""#!{sys.executable}
import os
from pathlib import Path
import shlex
import sys
assert not any({TOKEN!r} in arg or {USERNAME!r} in arg for arg in sys.argv[1:])
assert not any(key in os.environ for key in ("DEPLOY_GHCR_TOKEN", "DEPLOY_GHCR_USERNAME", "username", "token"))
assert "deploy@host.test" in sys.argv[1:-1]
assert shlex.split(sys.argv[-1]) == [
    "timeout", "--kill-after=5s", "40s", "python3", "-I", "-S", "-B", "-c",
    Path({str(PROBE_PATH)!r}).read_text().rstrip("\\n"), "worker", {SHA!r},
]
assert sys.stdin.buffer.read() == {CREDENTIALS!r}
sys.exit(int(os.environ["SSH_STATUS"]))
""")
            ssh.chmod(0o700)
            env = {
                "PATH": f"{directory}{os.pathsep}{os.defpath}",
                "DEPLOY_GHCR_USERNAME": USERNAME,
                "DEPLOY_GHCR_TOKEN": TOKEN,
                "username": "preexisting environment value",
                "token": "preexisting environment value",
            }
            for ssh_status, expected in [(0, 0), (41, 41), (42, 42), (124, 43), (255, 43)]:
                with self.subTest(ssh_status=ssh_status):
                    result = subprocess.run(
                        ["bash", str(SSH_PROBE_PATH), "worker", "host.test", "/test/key", SHA],
                        env=dict(env, SSH_STATUS=str(ssh_status)), capture_output=True, timeout=5,
                    )
                    self.assertEqual(result.returncode, expected, result.stderr)
                    self.assertEqual((result.stdout, result.stderr), (b"", b""))


if __name__ == "__main__":
    unittest.main()
