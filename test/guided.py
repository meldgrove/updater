"""Fresh installation on a disposable CI runner with systemd. Run as root
from the app checkout with the app name and the local CI image as arguments.
"""
import json
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.request
from contextlib import ExitStack
from pathlib import Path

REGISTRY = "registry:3.1.2@sha256:82f6ff4a7f982960c8aa51617fea3aabc485df6e55cce80d22deb1de36f1bc3c"


def port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def test_install(app, image, folder, cleanup):
    project = folder.name
    watcher = f"meldgrove-updater-{project}.path"

    def run(*cmd, **kwargs):
        return subprocess.run(cmd, check=True, cwd=folder, text=True, **kwargs)

    def compose(*cmd):
        return run("docker", "compose", *cmd, stdout=subprocess.PIPE).stdout.strip()

    # Publish only to a private fixture registry. The updater uses HTTP for
    # loopback registries. Share its network namespace with the registry so
    # localhost works for both Docker on the runner and the updater.
    registry_port = port()
    repository = f"localhost:{registry_port}/{app}"
    tag = f"{repository}:1.0.0"
    run("docker", "network", "create", project)
    cleanup.callback(subprocess.run, ["docker", "network", "rm", project])
    run(
        "docker", "run", "-d", "--name", project, "--network", project,
        "--network-alias", "updater", "--publish", f"127.0.0.1:{registry_port}:{registry_port}",
        "-e", f"REGISTRY_HTTP_ADDR=:{registry_port}", REGISTRY,
    )
    cleanup.callback(subprocess.run, ["docker", "rm", "-fv", project])
    for _ in range(30):
        try:
            with urllib.request.urlopen(f"http://127.0.0.1:{registry_port}/v2/", timeout=1):
                break
        except OSError:
            time.sleep(0.5)
    else:
        run("docker", "logs", project)
        raise SystemExit("Local registry did not start")
    run("docker", "tag", image, tag)
    cleanup.callback(subprocess.run, ["docker", "rmi", tag])
    run("docker", "push", "--quiet", tag)

    for name in ("meldgrove", "compose.postgres.yaml"):
        shutil.copy(name, folder)
    source = Path("compose.yaml").read_text()
    assert f"ghcr.io/meldgrove/{app}:" in source
    source = source.replace(f"ghcr.io/meldgrove/{app}:", f"{repository}:")
    source = source.replace("\n  updater:\n", f"\n  updater:\n    network_mode: container:{project}\n", 1)
    source += f"\nnetworks:\n  default:\n    external: true\n    name: {project}\n"
    (folder / "compose.yaml").write_text(source)

    def teardown():
        if (folder / ".env").exists():
            subprocess.run(["systemctl", "disable", "--now", watcher], cwd=folder)
            subprocess.run(["docker", "compose", "-p", project, "down", "-v", "-t", "1"], cwd=folder)

    cleanup.callback(teardown)
    # Domain, port, bundled database, sign-in issuer, default client ID and test credential.
    answers = f"{app}.example.invalid\n{port()}\n\nhttps://id.example.invalid\n\n{secrets.token_hex(32)}\n"
    run("./meldgrove", "install", app, "--version", "1.0.0", input=answers)
    run("./meldgrove", "check", app)

    def verify(channel):
        run("systemctl", "is-enabled", "--quiet", watcher)
        run("systemctl", "is-active", "--quiet", watcher)
        status = json.loads(compose("exec", "-T", "updater", "updater", "status"))
        assert status["channel"] == channel and status["automatic"] == (channel == "stable")
        assert status["apiToken"] and status["mode"] == "host" and status["installed"] == "1.0.0"
        assert status["checkedAt"] and not status["error"]

    verify("stable")
    settings = (folder / ".env").read_bytes()
    compose("exec", "-T", "updater", "updater", "channel", "manual")
    run("systemctl", "disable", "--now", watcher)
    if subprocess.run(["./meldgrove", "check", app], cwd=folder).returncode == 0:
        raise SystemExit("Check missed a disabled watcher")
    # Reproduce an app-only deployment. The named volume retains Manual mode.
    compose("rm", "--stop", "--force", "updater")
    run("./meldgrove", "repair", app)
    run("./meldgrove", "check", app)
    verify("manual")
    assert (folder / ".env").read_bytes() == settings
    print("Fresh install, disabled watcher detection and missing updater repair passed.")


if __name__ == "__main__":
    app, image = sys.argv[1:]
    with tempfile.TemporaryDirectory(prefix=f"guided-{app}-") as path, ExitStack() as cleanup:
        test_install(app, image, Path(path), cleanup)
