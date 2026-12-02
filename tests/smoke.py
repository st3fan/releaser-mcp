"""Run the single-image release on a Linux host with Git, Docker and Compose."""
import base64
import json
import os
from pathlib import Path
import re
import secrets
import socket
import subprocess
import tempfile
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

ROOT = Path(__file__).resolve().parents[1]


def run(*args, **kwargs):
    return subprocess.check_output(args, text=True, **kwargs).strip()


def request(url, token=None, payload=None):
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    data = json.dumps(payload).encode() if payload is not None else None
    try:
        with urlopen(Request(url, data=data, headers=headers), timeout=5) as res:
            return res.status, json.load(res)
    except HTTPError as exc:
        return exc.code, None


def main(tmp):
    name = "release-smoke-" + secrets.token_hex(5)
    token = secrets.token_hex(32)
    # This bcrypt fixture is valid only for the disposable local registry.
    (tmp / "htpasswd").write_text("tester:$2b$05$abcdefghijklmnopqrstuu7OjSC5efHIaOgfhQbNBVvZI8gWKbS7y\n")
    registry = run("docker", "run", "-d", "--rm", "-p", "127.0.0.1::5000",
                   "-v", f"{tmp}/htpasswd:/auth/htpasswd:ro",
                   "-e", "REGISTRY_AUTH=htpasswd", "-e", "REGISTRY_AUTH_HTPASSWD_REALM=smoke",
                   "-e", "REGISTRY_AUTH_HTPASSWD_PATH=/auth/htpasswd", "registry:2")
    compose = ["docker", "compose", "--env-file", "/dev/null", "-p", name,
               "-f", str(ROOT / "docker-compose.yaml"), "-f", str(tmp / "smoke.yaml")]
    image = None
    env = dict(os.environ, RELEASE_API_TOKEN=token, RELEASE_CONFIG_DIR=str(tmp / "config"),
               RELEASE_AUTH_DIR=str(tmp / "auth"), RELEASE_DOCKER_SOCKET="/var/run/docker.sock")
    try:
        address = run("docker", "port", registry, "5000/tcp")
        env.update(REGISTRY_URL=address, REGISTRY_USERNAME="tester", REGISTRY_PASSWORD="smoke-password")
        image = address + "/demo:1.0.0"
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        for sub in ["config", "auth", "src"]:
            (tmp / sub).mkdir()
        source = tmp / "src"
        run("git", "init", "-q", "-b", "main", str(source))
        (source / "Dockerfile").write_text('FROM scratch\nCOPY . /src/\nCMD ["/unused"]\n')
        (source / "marker").write_text("release fixture\n")
        run("git", "-C", str(source), "add", ".")
        run("git", "-C", str(source), "-c", "user.name=Smoke", "-c", "user.email=test@example.invalid",
            "commit", "-qm", "Fixture")
        run("git", "clone", "--bare", "-q", str(source), str(tmp / "remote.git"))
        commit = run("git", "-C", str(source), "rev-parse", "HEAD")
        (tmp / "auth/.gitconfig").write_text("[safe]\n\tdirectory = /fixture.git\n")
        cfg = {"listen": f"127.0.0.1:{port}", "database": "/data/releases.sqlite",
               "tokens": {"RELEASE_API_TOKEN": ["demo"]}}
        p = {"repository": "/fixture.git", "branch": "main", "registry": address,
             "images": [{"name": "demo", "dockerfile": "Dockerfile", "context": "."}]}
        (tmp / "config/config.json").write_text(json.dumps(cfg))
        (tmp / "config/projects.json").write_text(json.dumps({"demo": p, "other": p}))
        # Use loopback from both the Docker daemon and the controller for this test.
        (tmp / "smoke.yaml").write_text(f"""services:
  controller:
    image: {name}-controller
    network_mode: host
    ports: !reset []
    volumes:
      - {tmp}/remote.git:/fixture.git
""")
        run(*compose, "up", "-d", "--build", env=env)
        url = f"http://127.0.0.1:{port}/projects/demo/releases"
        for _ in range(100):
            try:
                assert request(url + "/unknown")[0] == 401
                break
            except URLError:
                time.sleep(0.1)
        payload = {"ref": "HEAD", "version": "1.0.0"}
        assert request(url, payload=payload)[0] == 401
        assert request(url, token, payload)[0] == 400
        payload["confirm"] = False
        assert request(url.replace("/demo/", "/other/"), token, payload)[0] == 401
        code, job = request(url, token, payload)
        assert code == 202 and job["commit"] == commit, (code, job)
        assert request(url, token, payload)[0] == 409
        status_url = url + "/" + job["id"]
        for _ in range(240):
            _, job = request(status_url, token)
            if job["status"] in ("completed", "failed", "interrupted"):
                break
            time.sleep(0.5)
        assert job["status"] == "completed", job
        assert re.fullmatch("sha256:[a-f0-9]{64}", job["digest"])
        manifest_request = Request(f"http://{address}/v2/demo/manifests/1.0.0",
                                   headers={"Accept": ", ".join([
                                       "application/vnd.oci.image.index.v1+json",
                                       "application/vnd.oci.image.manifest.v1+json",
                                       "application/vnd.docker.distribution.manifest.list.v2+json",
                                       "application/vnd.docker.distribution.manifest.v2+json"])})
        auth = base64.b64encode(b"tester:smoke-password").decode()
        manifest_request.add_header("Authorization", "Basic " + auth)
        with urlopen(manifest_request, timeout=5) as manifest:
            assert manifest.headers["Docker-Content-Digest"] == job["digest"]
        assert run("git", "--git-dir", str(tmp / "remote.git"), "rev-parse", "v1.0.0") == commit
        cid = run("docker", "create", image)
        try:
            run("docker", "cp", cid + ":/src", str(tmp / "contents"))
            assert sorted(p.name for p in (tmp / "contents").iterdir()) == ["Dockerfile", "marker"]
        finally:
            run("docker", "rm", cid)
        run(*compose, "restart", "controller", env=env)
        for _ in range(100):
            try:
                assert request(status_url, token)[1] == job
                break
            except URLError:
                time.sleep(0.1)
        else:
            raise AssertionError("controller did not restart")
        print("Single-image release, registry digest, Git tag, build context, auth and restart verified.")
    finally:
        if (tmp / "smoke.yaml").exists():
            subprocess.run([*compose, "down", "-v"], env=env, check=True)
        run("docker", "rm", "-f", registry)
        for tag in [image, name + "-controller"]:
            if tag:
                subprocess.run(["docker", "image", "rm", tag], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory:
        main(Path(directory))
