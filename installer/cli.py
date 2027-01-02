"""Install a standard Meldgrove Compose release or check its existing updater."""

import argparse
from contextlib import contextmanager
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys
import tempfile
import time

if __package__:
    from . import settings
else:
    import settings

APPS = ("hub", "crm", "event", "helpdesk", "iam", "backup")
ENV = Path(".env")
# Review the host script before trusting another version to run as root.
HOST_SETUP = "b07e7f7a6103b9264f45867a4e802dd8c1aca0a681f9f9dc5267c682af9c023d"
VERSION = r"[0-9]+\.[0-9]+\.[0-9]+(?:-(?:rc|main)\.[1-9][0-9]*@sha256:[a-f0-9]{64})?"


def run(*args, stdin="", error):
    # Compose diagnostics and rendered configuration can contain secrets.
    result = subprocess.run(args, input=stdin, capture_output=True, text=True)
    if result.returncode:
        raise ValueError(error)
    return result.stdout


def version_for_install(version):
    if not version and Path(".git").exists():
        tags = run("git", "tag", "--points-at", "HEAD", error="Cannot read the release tag.")
        versions = [t[1:] for t in tags.splitlines() if re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", t)]
        if len(versions) == 1:
            version = versions[0]
    version = version or input("Exact image version matching these Compose files: ").strip()
    if not re.fullmatch(VERSION, version):
        raise ValueError("Use an exact release (X.Y.Z) or a development build pinned by digest.")
    return version


def new_env(app, version, handoff=None):
    name = app.upper() + "_VERSION"
    values = settings.collect(app, handoff) if handoff else settings.collect(app)
    values["UPDATER_TOKEN"] = secrets.token_hex(32)
    return f"{name}={version}\n" + "".join(f"{key}='{value}'\n" for key, value in values.items())


def with_token(text):
    """Fill a missing or explicitly empty token. Keep all other bytes intact."""
    assignments = list(re.finditer(r"(?m)^[ \t]*(?:export[ \t]+)?UPDATER_TOKEN[ \t]*[=:](.*)$", text))
    if len(assignments) > 1:
        raise ValueError("Keep only one UPDATER_TOKEN assignment in .env.")
    line = "UPDATER_TOKEN='" + secrets.token_hex(32) + "'"
    if not assignments:
        return text + ("" if text.endswith("\n") else "\n") + line + "\n"
    match = assignments[0]
    if re.fullmatch(r"""\s*(?:''|"")?\s*(?:#.*)?""", match[1]):
        return text[:match.start()] + line + text[match.end():]
    return text


def validate(config, app, service):
    services = config["services"]
    if "updater" not in services or service not in services:
        raise ValueError("Use the full server compose.yaml for this app, including the updater.")
    web, updater = services[service], services["updater"]
    client, server = web.get("environment", {}), updater.get("environment", {})
    if server.get("VERSION_VARIABLE") != app.upper() + "_VERSION" or not web.get("image") or server.get("IMAGE") != web["image"]:
        raise ValueError("The updater must track this app's image and version variable.")
    if not re.search(":" + VERSION + "$", web["image"]):
        raise ValueError("Pin the exact running image version before enabling the host updater.")
    if server.get("DEPLOY_HOOK_URL"):
        raise ValueError("A platform deploy hook is configured. Use the platform's update settings.")
    if updater.get("ports") or updater.get("network_mode") == "host":
        raise ValueError("Keep the updater private. Remove its published ports or host networking.")
    if not any(v["target"] == "/trigger" and v["type"] == "volume" and v.get("source")
               for v in updater.get("volumes", [])):
        raise ValueError("The updater needs a named volume at /trigger.")
    if client.get("UPDATER_URL") != "http://updater:8080":
        raise ValueError("Set UPDATER_URL to http://updater:8080 in the server configuration.")
    token = client.get("UPDATER_TOKEN")
    if not token or not token.strip() or server.get("API_TOKEN") != token:
        raise ValueError("Configure one shared UPDATER_TOKEN for the app and updater.")


@contextmanager
def env_file(original, candidate):
    if candidate == original:
        yield ENV
        return
    with tempfile.NamedTemporaryFile(dir=".", mode="w", delete=False) as file:
        path = Path(file.name)
        try:
            file.write(candidate)
            file.flush()
            yield path
        finally:
            path.unlink(missing_ok=True)


def prepare(app, service, action, original, candidate):
    # Render before committing anything. Only a fresh install may create .env.
    with env_file(original, candidate) as path:
        rendered = run("docker", "compose", "--env-file", str(path), "config", "--format", "json",
                       error="Cannot render Compose. Check the release files and required .env settings.")
        config = json.loads(rendered)
        validate(config, app, service)
        project = config["name"]
        label = "label=com.docker.compose.project=" + project
        containers = run("docker", "ps", "-aq", "--filter", label, error="Cannot inspect the project.").split()
        if action == "install":
            volumes = run("docker", "volume", "ls", "-q", "--filter", label, error="Cannot inspect volumes.")
            if containers or volumes or Path(f"/etc/systemd/system/meldgrove-updater-{project}.path").exists():
                raise ValueError("This Compose project already exists. Restore its original settings first.")
            os.link(path, ENV)
        else:
            if not containers:
                raise ValueError("No existing project here. Check the directory and COMPOSE_PROJECT_NAME.")
            objects = json.loads(run("docker", "inspect", *containers, error="Cannot inspect the app."))
            for obj in objects:
                labels = obj["Config"]["Labels"]
                if labels.get("com.docker.compose.project.working_dir") != str(Path.cwd()):
                    raise ValueError("Another directory owns this Compose project.")
            if action == "repair":
                guard_repair(objects, service, config)
                if candidate != original:
                    if ENV.read_bytes() != original.encode():
                        raise ValueError("Settings changed during repair. Try again.")
                    os.replace(path, ENV)
    return project


def guard_repair(objects, service, config):
    unit = "meldgrove-updater-" + config["name"] + ".service"
    state = run("systemctl", "show", "-p", "ActiveState", "--value", unit,
                error="Cannot inspect the installation service.").strip()
    if state not in ("inactive", "failed"):
        raise ValueError("Wait for the current installation to finish before repair.")
    for obj in objects:
        labels = obj["Config"]["Labels"]
        if labels.get("com.docker.compose.service") == service and obj["State"]["Running"]:
            image = config["services"][service]["image"]
            image_id = run("docker", "image", "inspect", "--format", "{{.Id}}", image,
                           error="Restore the installed app image before repair.").strip()
            if obj["Image"] != image_id:
                raise ValueError("The local image differs from the running app. Restore the exact pin first.")
            return
    raise ValueError("Start the existing app with its original Compose files before repairing updates.")


def start(action, service):
    print("Starting the full stack…" if action == "install" else "Restoring the updater connection…", flush=True)
    command = ["docker", "compose", "up", "-d", "--wait", "--wait-timeout", "300"]
    if action == "repair":
        command.extend(["--no-deps", "updater", service])
    run(*command, error="Compose failed. Check docker compose ps -a and logs. Settings remain in .env.")
    script = run("docker", "compose", "exec", "-T", "updater", "updater", "host-setup",
                 error="Cannot read host setup. Check the updater image.")
    if hashlib.sha256(script.encode()).hexdigest() != HOST_SETUP:
        raise ValueError("Unrecognised host setup script: this launcher is for another updater version. "
                         "Nothing changed in the server's update scripts. Use compose.yaml and meldgrove "
                         "from the same app release, start the stack, then run repair.")
    run("sh", "-s", stdin=script, error="Host setup failed. Check systemd, Docker and the trigger volume.")


# Test from the app's network and credentials, never from a published host port.
PROBE = """
const { UPDATER_URL: url, UPDATER_TOKEN: token, APP_VERSION: version } = process.env;
function fail(message) { console.log(JSON.stringify({ problem: message })); process.exit(0); }
if (url !== 'http://updater:8080' || !token) fail('The running app lacks the updater settings.');
async function get(headers) {
  return fetch(url + '/v1/status', { headers, redirect: 'error', signal: AbortSignal.timeout(3000) });
}
if ((await get({})).status !== 401) fail('The updater must require authentication.');
const response = await get({ Authorization: 'Bearer ' + token });
if (!response.ok) fail('The updater rejected the app request (HTTP ' + response.status + ').');
const s = await response.json();
if (!s.apiToken || s.mode !== 'host') fail('The updater has no authenticated host connection.');
if (!version || version !== s.installed) fail('The app and updater versions disagree.');
if (s.error) fail('Release lookup failed. Check registry access and updater logs.');
if (!s.checkedAt) fail('No successful release check yet.');
console.log(JSON.stringify({ version, channel: s.channel, automatic: s.automatic, checked: s.checkedAt }));
"""


def verify(project, service, action):
    unit = f"meldgrove-updater-{project}.path"
    for state in ("enabled", "active"):
        run("systemctl", "is-" + state, "--quiet", unit, error=f"{unit} is not {state}.")
    container = run("docker", "compose", "ps", "-q", "updater", error="Cannot find the updater.").strip()
    if not container:
        raise ValueError("The updater is not running.")
    trigger = run("docker", "inspect", "-f",
                  '{{range .Mounts}}{{if eq .Destination "/trigger"}}{{.Source}}{{end}}{{end}}',
                  container, error="Cannot locate the updater volume.").strip()
    if not trigger or f"PathExists={trigger}/deploy" not in Path("/etc/systemd/system", unit).read_text().splitlines():
        raise ValueError("The host watcher does not monitor the updater volume.")
    if run("docker", "port", container, error="Cannot check updater ports."):
        raise ValueError("The running updater has a published port.")
    deadline = time.monotonic() + (0 if action == "check" else 90)
    while True:
        try:
            result = run("docker", "compose", "exec", "-T", service, "node", "--input-type=module", "-",
                         stdin=PROBE, error="The running app cannot reach the updater. Check the Compose network.")
            status = json.loads(result)
            if "problem" in status:
                raise ValueError(status["problem"])
            break
        except ValueError:
            if time.monotonic() >= deadline:
                raise
            time.sleep(2)
    if action == "install" and (status["channel"] != "stable" or not status["automatic"]):
        raise ValueError("This fresh installation did not start on automatic Stable updates.")
    print(f"App {status['version']} connected. Private API and host watcher verified.")
    print(f"Update mode {status['channel']}. Last successful check {status['checked']}.")


def pilot(review):
    """Run the trusted IAM checkout's disposable ZITADEL test as the desktop user."""
    if os.geteuid() == 0:
        raise ValueError("Run the pilot without sudo.")
    folder = Path("tests/browser/zitadel")
    if any(os.path.lexists(path) for path in (ENV, folder / ".env")):
        raise ValueError("Settings already exist. Use a fresh IAM checkout for the pilot.")
    runner = folder / "pilot.mjs"
    for path in (runner, folder / "compose.yaml"):
        if not path.is_file() or path.resolve() != Path.cwd() / path:
            raise ValueError("Use a trusted IAM checkout with the bundled ZITADEL pilot.")
    if review and not sys.stdin.isatty():
        raise ValueError("Use a desktop terminal for --review.")

    # Keep browser settings. No inherited deployment secrets, remote Docker
    # context, Compose project, image overrides or Node preload options.
    keep = ("PATH", "HOME", "TMPDIR", "LANG", "CHROME", "PLAYWRIGHT_BROWSERS_PATH",
            "XDG_RUNTIME_DIR", "DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY")
    env = {key: os.environ[key] for key in keep if key in os.environ}
    env.update(DOCKER_HOST="unix:///var/run/docker.sock", BUILDX_BUILDER="default")
    print("Starting the disposable ZITADEL pilot with synthetic users and virtual passkeys.", flush=True)
    # The runner owns teardown and must receive interrupts directly.
    os.execvpe("node", ["node", str(runner)] + (["--review"] if review else []), env)


BUNDLE_COMPOSE = ("compose.yaml", "compose.postgres.yaml", "compose.bundled.yaml")
BUNDLE_FILES = ("install.py", "roles.json", "proxy.conf", "access.sql", "recovery.sql",
                "directory.sql", "reserve.sql")


def local_path(value):
    path = Path(os.path.abspath(value))
    if path != Path(os.path.realpath(value)) or path.is_symlink():
        raise ValueError("Use paths without symbolic links.")
    return path


def bundle_state(state):
    """Check private paths here. IAM validates the saved project and checkout before use."""
    if not state.is_dir() or state.stat().st_uid != os.getuid() or state.stat().st_mode & 0o077:
        raise ValueError("Use a private installation directory owned by this user.")
    saved = state / ".env"
    for path in (saved, state / ".lock"):
        if path != saved and not os.path.lexists(path):
            continue
        if path.is_symlink() or not path.is_file():
            raise ValueError("Use regular files for the installation settings and lock.")
        info = path.stat()
        if info.st_uid != os.getuid() or info.st_mode & 0o077 or info.st_nlink != 1:
            raise ValueError("Protect the installation settings and lock with owner-only permissions.")


def bundled(guide=None):
    """Hand off to the selected IAM release. Never run host setup for a bundle."""
    parser = argparse.ArgumentParser(prog="meldgrove bundled", description=bundled.__doc__)
    parser.add_argument("app", choices=["iam"])
    parser.add_argument("action", choices=["install", "first", "start", "rotate", "add"])
    parser.add_argument("state")
    parser.add_argument("config", nargs="?")
    parser.add_argument("origin", nargs="?")
    args = parser.parse_args(sys.argv[2:] if not guide else ["iam", "install", guide.bundled])
    if args.action == "add":
        if args.config not in set(APPS) - {"iam"} or not args.origin:
            parser.error("Use bundled iam add STATE APP HTTPS_ORIGIN")
    elif args.origin or (not guide and (args.action == "install") != (args.config is not None)):
        parser.error("Supply the configuration JSON for bundled iam install only")
    if os.geteuid() == 0:
        raise ValueError("Run bundled IAM without sudo.")
    folder = Path("bundled")
    if any(os.path.lexists(path) for path in (ENV, folder / ".env")):
        raise ValueError("Use a separate IAM checkout without existing settings.")
    if not folder.is_dir() or any(path.stat().st_mode & 0o002 for path in (Path.cwd(), folder)):
        raise ValueError("Protect the IAM checkout from changes by other users.")
    files = [Path(name) for name in BUNDLE_COMPOSE] + [folder / name for name in BUNDLE_FILES]
    for path in files:
        if not path.is_file() or path.resolve() != Path.cwd() / path or path.stat().st_mode & 0o002:
            raise ValueError("Use a trusted IAM checkout with the bundled installer.")
    state = local_path(args.state)
    if state.is_relative_to(Path.cwd()):
        raise ValueError("Keep the private installation directory outside the checkout.")
    command = ["python3", "-IsB", str(folder / "install.py"), args.action, str(state)]
    if args.action == "install":
        if os.path.lexists(state) or not state.parent.is_dir():
            raise ValueError("Choose a new state directory under an existing directory.")
        if guide:
            if not sys.stdin.isatty() or not sys.stdout.isatty():
                raise ValueError("Use an interactive terminal for guided sign-in setup.")
            command[3] = "guide"
            command.append(version_for_install(guide.version))
        else:
            config = local_path(args.config)
            if not config.is_file() or config.stat().st_mode & 0o002:
                raise ValueError("Use a regular configuration file protected from changes by other users.")
            command.append(str(config))
    else:
        bundle_state(state)
        if args.action == "add":
            command.extend([args.config, args.origin])
        if args.action == "first" and not sys.stdout.isatty():
            raise ValueError("Use a private interactive terminal for enrollment.")
    # Keep local registry authentication. Discard project, image, Python and remote Docker overrides.
    env = {"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": str(Path.home()),
           "DOCKER_HOST": "unix:///var/run/docker.sock"}
    os.execvpe("python3", command, env)


def first_admin(app, service):
    """Confirm exactly one dry run, without requiring the operator to compose a mapping."""
    if not sys.stdin.isatty() or not sys.stdout.isatty():
        raise ValueError("Use a private terminal for the first administrator.")
    hub = app == "hub"
    command = ["docker", "compose", "exec", "-T", service]
    command.extend(["node", "apps/server/dist/cli.mjs", "people"] if hub else ["cli", "staff"])
    command.append("bundle-first")
    subject = input("Verified numeric subject from IAM > ")
    if not re.fullmatch(r"[0-9]{1,32}", subject):
        raise ValueError("Check the verified IAM subject.")
    account = {"subject": subject}
    if not hub:
        # These fields go to CRM as JSON on stdin. Names may contain apostrophes.
        account.update(name=input("Display name > "), email=input("Account email > "))
        if any(not v.isprintable() or not v.strip() or v != v.strip() for v in account.values()):
            raise ValueError("Enter a name and email without surrounding spaces.")
    body = json.dumps(account)
    problem = ("Check IAM approval and protected recovery. " +
               ("Attempt Hub sign-in once first." if hub else "Use an empty CRM."))
    response = run(*command, stdin=body, error=problem)
    try:
        review = json.loads(response)
        checksum = review["checksum" if hub else "review"]
        target = review["first"]["target"] if hub else review["target"]
        origin = target["app"] if hub else target["bundled"]["appOrigin"]
        issuer = target["issuer"]
        if (not re.fullmatch(r"[a-f0-9]{64}", checksum)
                or not re.fullmatch(settings.BUNDLED_ORIGIN, origin)
                or not re.fullmatch(settings.BUNDLED_ORIGIN, issuer)
                or (review["first"]["subject"] if hub else review["first"]) != subject):
            raise ValueError(problem)
    except (KeyError, TypeError, json.JSONDecodeError):
        raise ValueError(problem) from None
    print(f"First superadmin for {origin} via {issuer}, subject {subject}.")
    if input("Verify the owner and type the application domain to approve > ") != origin[8:]:
        raise ValueError("No approval. Application domain did not match.")
    run(*command, "--apply" if hub else "--review", checksum, stdin=body,
        error="Could not confirm the approval. Check the current assignments before retrying.")
    print("First superadmin assigned. Sign in again with the verified passkey.")


def main():
    if sys.argv[1:2] == ["bundled"]:
        return bundled()
    parser = argparse.ArgumentParser(description=__doc__, epilog="For bundled IAM, use ./meldgrove bundled --help.")
    parser.add_argument("action", choices=["install", "repair", "check", "pilot", "first-admin"])
    parser.add_argument("app", choices=APPS)
    parser.add_argument("--bundled", help="new IAM state path or private Hub/CRM handoff file")
    parser.add_argument("--version", help="exact image version for a new installation")
    parser.add_argument("--review", action="store_true", help="pause during the local ZITADEL pilot")
    args = parser.parse_args()
    action, app = args.action, args.app
    if args.bundled is not None:
        if action != "install" or app not in ("iam", "hub", "crm") or not args.bundled or args.review:
            parser.error("Use install iam|hub|crm --bundled PATH")
        if app == "iam":
            return bundled(args)
    if action == "first-admin" and app not in ("hub", "crm"):
        parser.error("Use first-admin hub|crm")
    if action == "pilot":
        if app != "iam" or args.version is not None:
            parser.error("Use pilot iam [--review] in a fresh IAM checkout")
        return pilot(args.review)
    if args.review:
        parser.error("--review is for pilot iam only")
    if args.version and action != "install":
        parser.error("--version is for new installations only")
    if os.geteuid() or not Path("/run/systemd/system").is_dir():
        raise ValueError("Run as root on the Docker server with systemd.")
    if not Path("compose.yaml").is_file() or ENV.is_symlink():
        raise ValueError("Use the trusted app directory with compose.yaml and a regular .env.")
    # Do not let an exported tag, project name or secret override the saved settings.
    os.environ.clear()
    os.environ.update(PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", HOME="/root")
    os.umask(0o077)
    directory = os.open(".", os.O_RDONLY)
    fcntl.flock(directory, fcntl.LOCK_EX | fcntl.LOCK_NB)
    service = "app" if app == "crm" else "web"
    if action == "install":
        if ENV.exists():
            raise ValueError("Settings already exist. Use check or repair to keep this installation.")
        print("New installation with automatic Stable updates. Use an empty database.")
        original = None
        candidate = new_env(app, version_for_install(args.version), args.bundled)
    else:
        if not ENV.is_file():
            raise ValueError("No .env here. Restore the installation settings first.")
        if ENV.stat().st_mode & 0o077:
            raise ValueError("Protect the app credentials first with chmod 600 .env.")
        if action == "first-admin":
            return first_admin(app, service)
        original = ENV.read_bytes().decode()
        candidate = with_token(original) if action == "repair" else original
    project = prepare(app, service, action, original, candidate)
    if action != "check":
        start(action, service)
    verify(project, service, action)
    if action == "install":
        if args.bundled:
            print("Set up HTTPS. Back up .env privately. Approve this account in IAM.")
            if app == "hub":
                print("Attempt Hub sign-in once. It records the subject and grants no role.")
            print("Run sudo ./meldgrove first-admin " + app)
        else:
            print(settings.instructions(app))


if __name__ == "__main__":
    try:
        main()
    except (KeyboardInterrupt, EOFError):
        sys.exit("Setup cancelled.")
    except (ValueError, OSError) as error:
        sys.exit(f"Setup incomplete. {error}")
