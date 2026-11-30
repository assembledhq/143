"""Check exact release manifests from a target without touching Docker state."""

import base64
import http.client
import json
import re
import sys
from contextlib import closing
from urllib.parse import urlencode

REGISTRY = "ghcr.io"
IMAGES_BY_ROLE = {
    "app": ("143-server", "143-frontend"),
    "worker": ("143-server", "143-sandbox"),
}
MANIFEST_TYPES = ", ".join((
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.oci.image.manifest.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
    "application/vnd.docker.distribution.manifest.v2+json",
))
INVALID_CONFIG = 40
AUTH_DENIED = 41
MANIFEST_MISSING = 42
REGISTRY_UNAVAILABLE = 43
TOKEN_RESPONSE_LIMIT = 65536


class ProbeFailure(Exception):
    def __init__(self, status):
        self.status = status


def request(method, path, headers):
    # Use the fixed HTTPS origin and never follow redirects with credentials.
    with closing(http.client.HTTPSConnection(REGISTRY, timeout=8)) as connection:
        connection.request(method, path, headers=headers)
        with connection.getresponse() as response:
            if response.status in (401, 403):
                raise ProbeFailure(AUTH_DENIED)
            if response.status == 404 and method == "HEAD":
                raise ProbeFailure(MANIFEST_MISSING)
            if response.status != 200:
                raise ProbeFailure(REGISTRY_UNAVAILABLE)
            return response.read(TOKEN_RESPONSE_LIMIT + 1)


def check_manifest(image, sha, basic_auth):
    repository = f"assembledhq/{image}"
    query = urlencode({"service": REGISTRY, "scope": f"repository:{repository}:pull"})
    body = request("GET", f"/token?{query}", {
        "Accept": "application/json",
        "Authorization": f"Basic {basic_auth}",
    })
    if len(body) > TOKEN_RESPONSE_LIMIT:
        raise ProbeFailure(REGISTRY_UNAVAILABLE)
    payload = json.loads(body)
    if not isinstance(payload, dict):
        raise ProbeFailure(REGISTRY_UNAVAILABLE)
    bearer = payload.get("token") or payload.get("access_token")
    if not isinstance(bearer, str) or not re.fullmatch(r"[a-zA-Z0-9._~+/-]+=*", bearer):
        raise ProbeFailure(REGISTRY_UNAVAILABLE)
    request("HEAD", f"/v2/{repository}/manifests/{sha}", {
        "Accept": MANIFEST_TYPES,
        "Authorization": f"Bearer {bearer}",
    })


def main(args, credentials):
    if len(args) != 2:
        return INVALID_CONFIG
    role, sha = args
    if role not in IMAGES_BY_ROLE or not re.fullmatch(r"[0-9a-f]{40}", sha):
        return INVALID_CONFIG

    username = credentials.readline(4097)
    token = credentials.readline(4097)
    if (len(username) < 2 or len(token) < 2
            or not username.endswith(b"\n") or not token.endswith(b"\n")
            or b":" in username or b"\r" in username + token):
        return INVALID_CONFIG
    basic_auth = base64.b64encode(username[:-1] + b":" + token[:-1]).decode("ascii")
    try:
        for image in IMAGES_BY_ROLE[role]:
            check_manifest(image, sha, basic_auth)
    except ProbeFailure as error:
        return error.status
    except (OSError, ValueError, http.client.HTTPException):
        return REGISTRY_UNAVAILABLE
    return 0


if __name__ == "__main__":
    # The caller maps these exits to fixed messages. Response bodies and
    # exception text can contain credentials and are never printed.
    sys.exit(main(sys.argv[1:], sys.stdin.buffer))
