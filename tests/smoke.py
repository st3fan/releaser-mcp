"""Run the confirmed multi-image release on a Linux host with Git, Docker and Compose."""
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
from urllib.parse import urlencode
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
        return exc.code, exc.read().decode()


class MCPClient:
    """Minimal Streamable HTTP client for the running Compose fixture."""

    def __init__(self, endpoint):
        self.endpoint = endpoint
        self.headers = {"Content-Type": "application/json",
                        "Accept": "application/json, text/event-stream"}
        self.next_id = 0
        init = self.send("initialize", {"protocolVersion": "2025-06-18", "capabilities": {},
                                        "clientInfo": {"name": "smoke", "version": "1"}})
        self.headers["MCP-Protocol-Version"] = init["protocolVersion"]
        self.send("notifications/initialized", {}, notification=True)

    def send(self, method, params, notification=False):
        message = {"jsonrpc": "2.0", "method": method, "params": params}
        if not notification:
            self.next_id += 1
            message["id"] = self.next_id
        req = Request(self.endpoint, headers=self.headers, data=json.dumps(message).encode())
        with urlopen(req, timeout=30) as res:
            if notification:
                assert res.status == 202
                return
            reply = json.load(res)
            assert reply["id"] == message["id"] and "result" in reply, reply
            return reply["result"]

    def tool(self, name, **arguments):
        result = self.send("tools/call", {"name": "release." + name, "arguments": arguments})
        assert not result.get("isError"), result
        return result["structuredContent"]


def wait_for_job(url, token):
    for _ in range(240):
        _, job = request(url, token)
        if job["status"] in ("completed", "failed", "interrupted"):
            return job
        time.sleep(0.5)
    raise AssertionError("release did not finish")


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
    env = dict(os.environ, MCP_BEARER_TOKEN="", RELEASE_API_TOKEN=token, RELEASE_CONFIG_DIR=str(tmp / "config"),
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
        (source / "worker").mkdir()
        (source / "worker/Dockerfile").write_text('FROM scratch\nCOPY payload /worker\nCMD ["/unused"]\n')
        (source / "worker/payload").write_text("worker fixture")
        (source / "marker").write_text("release fixture\n")
        run("git", "-C", str(source), "add", ".")
        run("git", "-C", str(source), "-c", "user.name=Smoke", "-c", "user.email=test@example.invalid",
            "commit", "-qm", "Fixture")
        run("git", "clone", "--bare", "-q", str(source), str(tmp / "remote.git"))
        commit = run("git", "-C", str(source), "rev-parse", "HEAD")
        (tmp / "auth/.gitconfig").write_text("[safe]\n\tdirectory = /fixture.git\n")
        cfg = {"listen": f"127.0.0.1:{port}", "database": "/data/releases.sqlite",
               "build_concurrency": 2, "tokens": {"RELEASE_API_TOKEN": ["demo", "solo"]}}
        p = {"repository": "/fixture.git", "branch": "main", "registry": address,
             "images": [{"name": "demo", "dockerfile": "Dockerfile", "context": "."},
                        {"name": "worker", "dockerfile":"worker/Dockerfile", "context":"worker"}]}
        (tmp / "config/config.json").write_text(json.dumps(cfg))
        (tmp / "config/projects.json").write_text(json.dumps({"demo": p, "other": p,
                                                            "solo": dict(p, images=p["images"][:1])}))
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
        assert request(url.replace("/demo/", "/other/"), token, payload)[0] == 401
        base = url.split("/projects/")[0]
        assert request(base + "/projects", token) == (200, ["demo", "solo"])
        assert request(url + "/latest", token)[0] == 404
        web_headers = {"Authorization": "Basic " + base64.b64encode(("operator:" + token).encode()).decode()}
        def web(path, form=None, headers=None):
            data = None if form is None else urlencode(form).encode()
            return urlopen(Request(base + path, data=data, headers=web_headers | (headers or {})), timeout=15)
        with web("/") as response:
            home = response.read().decode()
            assert "/ui/demo/prepare" in home and "/ui/other/prepare" not in home
        with web("/ui/demo/prepare", dict(version="0.8.0", ref="HEAD")) as response:
            card = response.read().decode()
            assert commit[:7] in card and "Start release" in card and "Docker images" in card
            plan_path = response.url[len(base):]
        try:
            web(plan_path+"/confirm", {}, {"Origin":"https://other.example"})
            raise AssertionError("cross-origin confirmation accepted")
        except HTTPError as exc:
            assert exc.code == 403
        with web(plan_path+"/cancel", {}) as response:
            assert "cancelled" in response.read().decode()
        code, discarded = request(url, token, dict(payload, version="0.9.0"))
        assert code == 201, (code, discarded)
        discarded_url = url + "/" + discarded["id"]
        assert request(discarded_url + "/cancel", token, {})[1]["status"] == "cancelled"
        assert request(discarded_url + "/confirm", token, {})[0] == 409
        code, job = request(url, token, payload)
        assert code == 201 and job["status"] == "pending_confirmation" and job["commit"] == commit
        assert len(job["images"]) == 2
        assert not run("git", "--git-dir", str(tmp / "remote.git"), "tag", "--list")
        assert request(url, token, payload)[0] == 409
        status_url = url + "/" + job["id"]
        # Break the second build on main after preparation. Confirmation must still use the old commit.
        (source / "worker/Dockerfile").write_text("INVALID_INSTRUCTION\n")
        run("git", "-C", str(source), "-c", "user.name=Smoke", "-c", "user.email=test@example.invalid",
            "commit", "-qam", "Advance branch")
        run("git", "-C", str(source), "push", str(tmp / "remote.git"), "main")
        with web("/ui/demo/" + job["id"] + "/confirm", {}) as response:
            assert response.status == 200
        job = wait_for_job(status_url, token)
        assert job["status"] == "completed", job
        for img in job["images"]:
            assert re.fullmatch("sha256:[a-f0-9]{64}", img["digest"])
            assert img["build_ms"] >= 0 and img["publish_ms"] >= 0
        assert request(url + "/latest", token)[1]["id"] == job["id"]
        assert request(url, token)[1][0]["id"] == job["id"]
        manifest_request = Request(f"http://{address}/v2/demo/manifests/1.0.0",
                                   headers={"Accept": ", ".join([
                                       "application/vnd.oci.image.index.v1+json",
                                       "application/vnd.oci.image.manifest.v1+json",
                                       "application/vnd.docker.distribution.manifest.list.v2+json",
                                       "application/vnd.docker.distribution.manifest.v2+json"])})
        auth = base64.b64encode(b"tester:smoke-password").decode()
        manifest_request.add_header("Authorization", "Basic " + auth)
        for img in job["images"]:
            repo = img["destination"].split("/")[-1].split(":")[0]
            manifest_request.full_url = f"http://{address}/v2/{repo}/manifests/1.0.0"
            with urlopen(manifest_request, timeout=5) as manifest:
                assert manifest.headers["Docker-Content-Digest"] == img["digest"]
        code, broken = request(url, token, dict(payload, version="1.0.1", confirm=False))
        assert code == 202
        assert wait_for_job(url + "/" + broken["id"], token)["status"] == "failed"
        for repo in ["demo","worker"]:
            manifest_request.full_url = f"http://{address}/v2/{repo}/manifests/1.0.1"
            try:
                urlopen(manifest_request, timeout=5).close()
                raise AssertionError("published image despite build failure")
            except HTTPError as exc:
                assert exc.code == 404
        assert not run("git", "--git-dir", str(tmp / "remote.git"), "tag", "--list", "v1.0.1")
        assert run("git", "--git-dir", str(tmp / "remote.git"), "rev-parse", "v1.0.0") == commit
        # Existing single-image clients still receive the original top-level fields.
        solo_url = url.replace("/demo/", "/solo/")
        code, single = request(solo_url, token, dict(payload, ref=commit, version="1.2.0", confirm=False))
        assert code == 202, (code, single)
        single = wait_for_job(solo_url + "/" + single["id"], token)
        assert single["status"] == "completed", single
        assert single["image"] == single["images"][0]["destination"]
        assert single["digest"] == single["images"][0]["digest"]
        assert request(url, token, dict(payload, version="1.2.0"))[0] == 409
        mcp = MCPClient(base + "/mcp")
        tools = mcp.send("tools/list", {})["tools"]
        names = {tool["name"] for tool in tools}
        uri = next(tool for tool in tools if tool["name"] == "release.prepare")["_meta"]["ui"]["resourceUri"]
        resource = mcp.send("resources/read", {"uri":uri})["contents"][0]
        assert resource["mimeType"] == "text/html;profile=mcp-app" and "Loading release" in resource["text"]
        assert names == {"release." + n for n in ("projects", "get", "list", "latest", "prepare", "confirm", "cancel")}
        assert mcp.tool("projects")["projects"] == ["demo", "other", "solo"]
        plan = mcp.tool("prepare", project="solo", ref=commit, version="1.3.0")
        assert plan["status"] == "pending_confirmation" and plan["commit"] == commit
        assert not run("git", "--git-dir", str(tmp / "remote.git"), "tag", "--list", "v1.3.0")
        review_result = mcp.send("tools/call", {"name":"release.get", "arguments":{"project":"solo","id":plan["id"]}})
        assert review_result["structuredContent"] == plan
        assert plan["id"] in review_result["_meta"]["reviewHtml"] and "Start release" in review_result["_meta"]["reviewHtml"]
        assert mcp.tool("cancel", project="solo", id=plan["id"])["status"] == "cancelled"
        review = mcp.tool("prepare", project="solo", ref=commit, version="1.3.1")
        approved = mcp.tool("confirm", project="solo", id=review["id"])
        assert approved["id"] == review["id"] and approved["status"] == "queued"
        duplicate = mcp.send("tools/call", {"name": "release.confirm",
                             "arguments": {"project": "solo", "id": review["id"]}})
        assert duplicate["isError"]
        confirmed = wait_for_job(solo_url + "/" + review["id"], token)
        assert confirmed["status"] == "completed" and confirmed["commit"] == review["commit"]
        queued = mcp.tool("prepare", project="solo", ref=commit, version="1.4.0", confirm=False)
        assert queued["status"] == "queued"
        published = wait_for_job(solo_url + "/" + queued["id"], token)
        assert published["status"] == "completed", published
        assert mcp.tool("latest", project="solo") == published
        assert mcp.tool("list", project="solo")["releases"][0] == published
        manifest_request.full_url = f"http://{address}/v2/demo/manifests/1.4.0"
        with urlopen(manifest_request, timeout=5) as manifest:
            assert manifest.headers["Docker-Content-Digest"] == published["digest"]
        assert run("git", "--git-dir", str(tmp / "remote.git"), "rev-parse", "v1.4.0") == commit
        cid = run("docker", "create", image)
        try:
            run("docker", "cp", cid + ":/src", str(tmp / "contents"))
            assert sorted(p.name for p in (tmp / "contents").iterdir()) == ["Dockerfile", "marker", "worker"]
        finally:
            run("docker", "rm", cid)
        logs = run(*compose, "logs", "--no-color", "controller", env=env)
        for marker in ("controller starting", 'route="/mcp"', 'tool="release.projects"', "release building", "via=git-push", "release completed"):
            assert marker in logs, f"missing controller log: {marker}"
        run(*compose, "restart", "controller", env=env)
        for _ in range(100):
            try:
                assert request(status_url, token)[1] == job
                break
            except URLError:
                time.sleep(0.1)
        else:
            raise AssertionError("controller did not restart")
        print("REST and MCP release flows, pinned confirmation, cancellation, project queries, both digests, build failure and restart verified.")
    finally:
        if (tmp / "smoke.yaml").exists():
            subprocess.run([*compose, "down", "-v"], env=env, check=True)
        run("docker", "rm", "-f", registry)
        for tag in [image, image and image.replace("/demo:", "/worker:"),
                    image and image.replace(":1.0.0", ":1.0.1"),
                    image and image.replace(":1.0.0", ":1.2.0"),
                    image and image.replace(":1.0.0", ":1.3.1"),
                    image and image.replace(":1.0.0", ":1.4.0"), name + "-controller"]:
            if tag:
                subprocess.run(["docker", "image", "rm", tag], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as directory:
        main(Path(directory))
