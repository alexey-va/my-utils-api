"""GitHub-hosted publisher and shared, streaming S3 transport. Python 3.11+, OpenSSL 3."""
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.error
import urllib.request

BASE = "https://storage.yandexcloud.net/ruscraftinresources/utils-delivery/v1/"
FILES = {
    "my-utils": ("image.tar.gz",),
    "my-utils-api": ("image.tar.gz",),
    "ruscrafting-website": ("image.tar.gz", "site.tar.gz"),
    "route-planner": ("route.zip",),
}
MAX = 384 * 1024**2
CHUNK = 4 * 1024**2
SHA = re.compile("[0-9a-f]{40}")


def require(ok, detail):
    if not ok:
        raise ValueError(detail)


def digest(path):
    with path.open("rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def cms(*args, data=None):
    return subprocess.run(["openssl", "cms", *map(str, args)], input=data, check=True,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=160).stdout


def sign(record, home):
    data = json.dumps(record, sort_keys=True, separators=(",", ":")).encode()
    return cms("-sign", "-binary", "-nodetach", "-nocerts", "-nosmimecap",
               "-md", "sha256", "-outform", "DER", "-signer", home / "cert.pem",
               "-inkey", home / "key.pem", data=data)


def verify(blob, certificate):
    require(0 < len(blob) < 16384, "invalid signed data size")
    return json.loads(cms("-verify", "-inform", "DER", "-binary", "-nointern",
                          "-certfile", certificate, "-CAfile", certificate,
                          "-no-CApath", "-no-CAstore", "-purpose", "any", data=blob))


def decrypt_grant(data, home):
    return json.loads(cms("-decrypt", "-inform", "DER", "-binary", "-recip", home / "cert.pem",
                          "-inkey", home / "key.pem", data=data))


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None


HTTP = urllib.request.build_opener(NoRedirect)


def read_small(url):
    with HTTP.open(urllib.request.Request(url, headers={"Cache-Control": "no-cache"}), timeout=20) as r:
        data = r.read(65537)
        require(0 < len(data) <= 65536, "unexpected S3 object size")
        return data


def put(url, target, body):
    # The temporary grant may be used for exactly one fixed object name.
    require(url.partition("?")[0] == target and "X-Amz-Signature=" in url, "unexpected upload target")
    length = len(body) if isinstance(body, bytes) else os.fstat(body.fileno()).st_size
    require(0 < length <= MAX, "invalid upload size")
    req = urllib.request.Request(url, data=body, method="PUT",
                                 headers={"Content-Type": "application/octet-stream",
                                          "Content-Length": str(length), "Cache-Control": "no-store"})
    with HTTP.open(req, timeout=170) as response:
        require(response.status == 200, "S3 upload failed")


def release_id(project):
    branch = "master" if project == "route-planner" else "main"
    repo = "alexey-va/" + project
    require(project in FILES and os.environ["GITHUB_REPOSITORY"] == repo, "wrong repository")
    require(os.environ["GITHUB_EVENT_NAME"] in ("push", "workflow_dispatch") and
            os.environ["GITHUB_REF"] == "refs/heads/" + branch, "wrong trigger")
    revision = os.environ["GITHUB_SHA"]
    require(SHA.fullmatch(revision), "wrong revision")
    request = urllib.request.Request(f"https://api.github.com/repos/{repo}/git/ref/heads/{branch}",
                                     headers={"Authorization": "Bearer " + os.environ["GH_TOKEN"]})
    with HTTP.open(request, timeout=20) as r:
        require(json.load(r)["object"]["sha"] == revision, "branch advanced, refusing stale release")
    return dict(project=project, revision=revision, run=int(os.environ["GITHUB_RUN_ID"]),
                attempt=int(os.environ["GITHUB_RUN_ATTEMPT"]))


def package(project, source, home, record):
    names = FILES[project]
    require(sorted(p.name for p in source.iterdir()) == sorted(names), "unexpected staging files")
    with tarfile.open(home / "payload.tar", "w", format=tarfile.USTAR_FORMAT) as tar:
        for name in names:
            p = source / name
            require(p.is_file() and not p.is_symlink() and 0 < p.stat().st_size < MAX, "invalid build file")
            tar.add(p, arcname=name, recursive=False)
    # OpenSSL buffers a complete DER message. Bound the largest message on both ends.
    payload = home / "sealed.tar"
    with (home / "payload.tar").open("rb") as src, tarfile.open(payload,"w",format=tarfile.USTAR_FORMAT) as dst:
        index = 0
        while raw := src.read(CHUNK):
            encoded = cms("-encrypt", "-binary", "-aes-256-gcm", "-outform", "DER",
                          home / "receiver.pem", data=raw)
            entry = tarfile.TarInfo(f"{index:04d}.cms")
            entry.size = len(encoded)
            dst.addfile(entry, io.BytesIO(encoded))
            index += 1
    # Verify the signed hash of the ciphertext BEFORE accepting or decrypting anything.
    (home / "release.cms").write_bytes(sign(dict(**record, sha256=digest(payload), created=int(time.time())), home))
    result = home / "current.tar"
    with tarfile.open(result, "w", format=tarfile.USTAR_FORMAT) as tar:
        for name in ("release.cms", "sealed.tar"):
            tar.add(home / name, arcname=name, recursive=False)
    return result


def publish(source, home):
    project = os.environ["GITHUB_REPOSITORY"].rsplit("/", 1)[-1]
    require(project in FILES, "unsupported project")
    identity = json.loads(os.environ.pop("DELIVERY_IDENTITY"))
    for name in ("cert.pem", "key.pem", "receiver.pem"):
        (home / name).write_text(identity.pop(name))
    base = BASE + project + "/"
    grant = decrypt_grant(read_small(base + "upload.cms"), home)
    record = release_id(project)
    result = package(project, source, home, record)
    require(record == release_id(project), "trigger changed")
    with result.open("rb") as f:
        put(grant["url"], base + "current.tar", f)
    expected = dict(**record, artifact=digest(result))
    print("S3 upload verified by HTTP response. Waiting for activation", project, record["revision"], flush=True)
    for _ in range(90):
        time.sleep(8)
        try:
            ack = verify(read_small(base + "receipt.cms"), home / "receiver.pem")
        except (urllib.error.URLError, TimeoutError, OSError):
            continue
        if all(ack.get(k) == v for k,v in expected.items()):
            require(ack.get("ok") is True, "activation failed, check deployment journal")
            print("Signed production receipt verified", project, record["revision"], flush=True)
            return
    raise TimeoutError("no matching production receipt")


if __name__ == "__main__":
    os.umask(0o077)
    try:
        with tempfile.TemporaryDirectory() as d:
            publish(Path(sys.argv[1]), Path(d))
    except Exception as exc:
        # Never log signed URLs, private keys or HTTP error bodies.
        detail = str(exc) if type(exc) is ValueError else type(exc).__name__
        print("Release stopped:", detail[:120], file=sys.stderr)
        sys.exit(1)
