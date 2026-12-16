"""Guards around the Linux installer. The apps also run test/guided.py on real stacks."""
import hashlib
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from installer import cli


class InstallerTest(unittest.TestCase):
    def test_setup_matches_the_reviewed_script(self):
        data = (Path(__file__).parents[1] / "host-setup.sh").read_bytes()
        self.assertEqual(hashlib.sha256(data).hexdigest(), cli.HOST_SETUP)

    def test_install_requires_exact_version(self):
        for bad in ["latest", "1.0", "1.0.0-main.1", "1.0.0\nUPDATE_COOLDOWN=0"]:
            with self.assertRaises(ValueError):
                cli.version_for_install(bad)
        self.assertEqual(cli.version_for_install("1.0.0"), "1.0.0")

    def test_token_repair(self):
        text = "HUB_VERSION=0.1.1\n# Keep this\nDATABASE_URL='secret#value'\n"
        for before in ["", "UPDATER_TOKEN=", "export UPDATER_TOKEN='' # empty"]:
            changed = cli.with_token(text + before)
            self.assertTrue(changed.startswith(text))
            self.assertRegex(changed[len(text):], r"^UPDATER_TOKEN='[a-f0-9]{64}'\n?$")
            self.assertEqual(changed, cli.with_token(changed))
        with self.assertRaises(ValueError):
            cli.with_token("UPDATER_TOKEN=secret\nUPDATER_TOKEN=\n")

    def test_private_settings_and_atomic_repair(self):
        with tempfile.TemporaryDirectory() as folder, patch.object(cli, "ENV", Path(folder) / ".env"):
            with cli.env_file(None, "existing") as path:
                os.link(path, cli.ENV)
                with self.assertRaises(FileExistsError):
                    os.link(path, cli.ENV)
            self.assertFalse(path.exists())
            with cli.env_file("existing", "new") as path:
                os.replace(path, cli.ENV)
            self.assertEqual(cli.ENV.read_text(), "new")
            self.assertEqual(cli.ENV.stat().st_mode & 0o777, 0o600)

    def test_reject_unsafe_stacks(self):
        web = {"image": "app:1.0.0", "environment": {
            "UPDATER_URL": "http://updater:8080", "UPDATER_TOKEN": "example"}}
        server = {"VERSION_VARIABLE": "HUB_VERSION", "IMAGE": web["image"], "API_TOKEN": "example"}
        updater = {"environment": server, "volumes": [
            {"type": "volume", "source": "trigger", "target": "/trigger"}]}
        def validate(values):
            cli.validate({"services": {"web": web, **values}}, "hub", "web")
        validate({"updater": updater})
        with self.assertRaises(ValueError):
            validate({})
        for changes in [
            {"ports": [8080]}, {"network_mode": "host"}, {"volumes": []},
            {"environment": {**server, "DEPLOY_HOOK_URL": "https://example.invalid"}},
            {"environment": {**server, "API_TOKEN": "different"}},
            {"environment": {**server, "VERSION_VARIABLE": "IAM_VERSION"}},
        ]:
            with self.subTest(changes=changes), self.assertRaises(ValueError):
                validate({"updater": {**updater, **changes}})

    def test_never_run_an_unreviewed_host_script(self):
        with patch.object(cli, "run", side_effect=["", "unknown"]) as run:
            with self.assertRaisesRegex(ValueError, "Unrecognised"):
                cli.start("install", "web")
        self.assertEqual(run.call_count, 2)


class PilotTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.addCleanup(os.chdir, Path.cwd())
        os.chdir(folder.name)
        self.pilot = Path("tests/browser/zitadel")
        self.pilot.mkdir(parents=True)
        for name in ("pilot.mjs", "compose.yaml"):
            (self.pilot / name).touch()

    def test_pilot_executes_only_local_runner(self):
        inherited = {
            "PATH": "/usr/bin", "HOME": "/home/test", "DISPLAY": ":1",
            "DATABASE_URL": "private", "OIDC_CLIENT_SECRET": "private",
            "DOCKER_HOST": "ssh://example.invalid", "DOCKER_CONTEXT": "remote",
            "COMPOSE_PROJECT_NAME": "existing", "COMPOSE_FILE": "compose.yaml",
            "PILOT_HUB": "other", "PILOT_IAM": "other", "NODE_OPTIONS": "--inspect",
        }
        for options in ([], ["--review"]):
            with (
                self.subTest(options=options),
                patch.dict(os.environ, inherited, clear=True),
                patch("sys.argv", ["meldgrove", "pilot", "iam", *options]),
                patch("sys.stdin.isatty", return_value=True),
                patch("os.geteuid", return_value=1000),
                patch("os.execvpe") as launch,
            ):
                cli.main()
                launch.assert_called_once_with("node", ["node", str(self.pilot / "pilot.mjs"), *options], {
                    "PATH": "/usr/bin", "HOME": "/home/test", "DISPLAY": ":1",
                    "DOCKER_HOST": "unix:///var/run/docker.sock", "BUILDX_BUILDER": "default",
                })
                self.assertFalse(Path(".env").exists())

    def test_pilot_rejects_root_existing_settings_and_symlinks(self):
        with patch("os.execvpe") as launch:
            with patch("os.geteuid", return_value=0), self.assertRaisesRegex(ValueError, "sudo"):
                cli.pilot(False)
            with patch("os.geteuid", return_value=1000):
                for env in (Path(".env"), self.pilot / ".env"):
                    env.write_text("unchanged")
                    with self.assertRaisesRegex(ValueError, "Settings already exist"):
                        cli.pilot(False)
                    self.assertEqual(env.read_text(), "unchanged")
                    env.unlink()
                runner = self.pilot / "pilot.mjs"
                runner.unlink()
                runner.symlink_to("compose.yaml")
                with self.assertRaisesRegex(ValueError, "trusted IAM checkout"):
                    cli.pilot(False)
            launch.assert_not_called()

    def test_pilot_does_not_change_the_other_commands(self):
        for args in (["install", "iam", "--review"], ["pilot", "hub"], ["pilot", "iam", "--version", "1.0.0"]):
            with (
                self.subTest(args=args),
                patch("sys.argv", ["meldgrove", *args]),
                patch("sys.stderr"),
                self.assertRaises(SystemExit) as result,
            ):
                cli.main()
            self.assertEqual(result.exception.code, 2)


class BundledTest(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.addCleanup(os.chdir, Path.cwd())
        self.root = Path(folder.name).resolve()
        checkout = self.root / "iam"
        (checkout / "bundled").mkdir(parents=True)
        os.chdir(checkout)
        for name in cli.BUNDLE_COMPOSE:
            Path(name).touch()
        for name in cli.BUNDLE_FILES:
            (Path("bundled") / name).touch()
        self.config = self.root / "config.json"
        self.config.write_text("{}")
        self.state = self.root / "state"
        self.state.mkdir(mode=0o700)
        self.saved = self.state / ".env"
        self.saved.write_text("unchanged")
        self.saved.chmod(0o600)
        self.launch = self.enter_patch(patch("os.execvpe"))
        self.enter_patch(patch("os.geteuid", return_value=1000))

    def enter_patch(self, mock):
        self.addCleanup(mock.stop)
        return mock.start()

    @staticmethod
    def invoke(*args):
        with patch("sys.argv", ["meldgrove", *args]):
            cli.main()

    def test_only_the_local_iam_installer_receives_arguments(self):
        env = {
            "PATH": "/untrusted", "HOME": "/home/test", "PYTHONPATH": "other",
            "DOCKER_HOST": "ssh://example.invalid", "DOCKER_CONTEXT": "remote", "DOCKER_CONFIG": "/other",
            "COMPOSE_PROJECT_NAME": "existing", "COMPOSE_FILE": "other", "IAM_VERSION": "latest",
            "OIDC_CLIENT_SECRET": "private", "DATABASE_URL": "private",
        }
        for args in (["install", "../new", "../config.json"], ["first", "../state"],
                     ["start", "../state"], ["rotate", "../state"]):
            with (self.subTest(args=args), patch.dict(os.environ, env, clear=True),
                  patch("sys.stdout.isatty", return_value=True)):
                self.invoke("bundled", "iam", *args)
                self.launch.assert_called_once_with("python3", [
                    "python3", "-IsB", "bundled/install.py", args[0], *map(os.path.abspath, args[1:]),
                ], {"PATH": "/usr/local/bin:/usr/bin:/bin", "HOME": "/home/test",
                    "DOCKER_HOST": "unix:///var/run/docker.sock"})
                self.launch.reset_mock()
        self.assertFalse(Path(".env").exists())
        self.assertFalse((self.root / "new").exists())
        self.assertEqual(self.saved.read_text(), "unchanged")

    def test_reject_invalid_invocations(self):
        for args in (["hub", "start", "../state"], ["iam", "install", "../new"],
                     ["iam", "rotate", "../state", "../config.json"], ["iam", "check", "../state"],
                     ["iam", "start", "../state", "--review"], ["iam", "start", "../state", "--version", "1.0.0"]):
            with self.subTest(args=args), patch("sys.stderr"), self.assertRaises(SystemExit) as result:
                self.invoke("bundled", *args)
            self.assertEqual(result.exception.code, 2)
        with patch("os.geteuid", return_value=0), self.assertRaisesRegex(ValueError, "sudo"):
            self.invoke("bundled", "iam", "start", "../state")
        with patch("sys.stdout.isatty", return_value=False), self.assertRaisesRegex(ValueError, "terminal"):
            self.invoke("bundled", "iam", "first", "../state")
        self.launch.assert_not_called()

    def test_require_fresh_checkout_and_safe_paths(self):
        install = ["bundled", "iam", "install", "../new", "../config.json"]
        for path in (Path(".env"), Path("bundled/.env")):
            path.symlink_to("missing")
            with self.assertRaises(ValueError):
                self.invoke(*install)
            path.unlink()
        for path in (Path("bundled/install.py"), Path("compose.bundled.yaml"), self.config):
            path.unlink()
            path.symlink_to(self.saved)
            with self.assertRaises(ValueError):
                self.invoke(*install)
            path.unlink()
            path.touch()
        for path in (Path("bundled"), Path("bundled/install.py"), self.config):
            original = path.stat().st_mode
            path.chmod(original | 0o002)
            with self.assertRaises(ValueError):
                self.invoke(*install)
            path.chmod(original)
        (self.root / "link").symlink_to(self.state)
        for state in ("inside", "../state", "../missing/new", "../link", "../link/new"):
            with self.subTest(state=state), self.assertRaises(ValueError):
                self.invoke("bundled", "iam", "install", state, "../config.json")
        self.launch.assert_not_called()

    def test_rotate_requires_private_state(self):
        def refused():
            with self.assertRaises(ValueError):
                self.invoke("bundled", "iam", "rotate", "../state")
            self.launch.assert_not_called()

        os.link(self.saved, self.root / "other")
        refused()
        (self.root / "other").unlink()
        for path in (self.state, self.saved):
            original = path.stat().st_mode
            path.chmod(original | 0o040)
            refused()
            path.chmod(original)
        (self.state / ".lock").symlink_to(self.config)
        refused()
        (self.state / ".lock").unlink()
        self.saved.unlink()
        self.saved.symlink_to(self.config)
        refused()


class GuidedSignInTest(unittest.TestCase):
    def test_guide_and_add_use_the_iam_launcher(self):
        with tempfile.TemporaryDirectory() as root:
            self.addCleanup(os.chdir, Path.cwd())
            os.chdir(root)
            Path("bundled").mkdir()
            for item in cli.BUNDLE_COMPOSE:
                Path(item).touch()
            for item in cli.BUNDLE_FILES:
                Path("bundled", item).touch()
            with (patch("os.geteuid", return_value=1000), patch("os.execvpe") as launch,
                  patch("sys.stdin.isatty", return_value=True), patch("sys.stdout.isatty", return_value=True)):
                BundledTest.invoke("install", "iam", "--bundled", "../fresh", "--version", "1.0.0")
                self.assertEqual(launch.call_args.args[1][-3:], ["guide", os.path.abspath("../fresh"), "1.0.0"])
                with patch.object(cli, "bundle_state"):
                    BundledTest.invoke("bundled", "iam", "add", "../existing", "crm", "https://crm.example.invalid")
                    self.assertEqual(launch.call_args.args[1][-2:], ["crm", "https://crm.example.invalid"])

    def test_first_admin_requires_confirmation_of_the_actual_target(self):
        for app in ("hub", "crm"):
            domain = app + ".example.invalid"
            origin = "https://" + domain
            target = {"issuer": "https://login.example.invalid", "app": origin, "bundled": {"appOrigin": origin}}
            dry = {"checksum": "a" * 64, "first": {"subject": "121", "target": target}} if app == "hub" else {
                "review": "b" * 64, "target": target, "first": "121"}
            answers = ["121"] if app == "hub" else ["121", "O'Brien", "admin@example.invalid"]
            for answer in (domain, "unrelated.example.invalid"):
                with (patch("sys.stdin.isatty", return_value=True), patch("sys.stdout.isatty", return_value=True),
                      patch("builtins.input", side_effect=answers+[answer]),
                      patch.object(cli,"run",return_value=cli.json.dumps(dry)) as run):
                    if answer != domain:
                        with self.assertRaises(ValueError):
                            cli.first_admin(app, "web")
                        run.assert_called_once()
                    else:
                        cli.first_admin(app,"web")
                        self.assertEqual(run.call_count, 2)
                        self.assertEqual(run.call_args.args[-1], dry.get("review",dry.get("checksum")))
                        self.assertEqual(run.call_args.kwargs["stdin"],run.call_args_list[0].kwargs["stdin"])
                        if app == "crm":
                            self.assertEqual(cli.json.loads(run.call_args.kwargs["stdin"])["name"], "O'Brien")

    def test_malformed_first_admin_response_never_applies(self):
        for result in ("{}", "null", "[]", "not-json", '{"checksum":null,"first":{"subject":"121","target":{}}}'):
            with (patch("sys.stdin.isatty", return_value=True), patch("sys.stdout.isatty", return_value=True),
                  patch("builtins.input", side_effect=["121"]), patch.object(cli, "run", return_value=result) as run):
                with self.assertRaisesRegex(ValueError, "Check IAM approval"):
                    cli.first_admin("hub", "web")
                run.assert_called_once()

    def test_private_app_handoff(self):
        with tempfile.TemporaryDirectory() as root:
            file = Path(root) / "settings"
            for app in ("hub", "crm"):
                domain = app + ".example.invalid"
                content = ("APP_URL=https://" + domain + "\nIAM_BUNDLED=1\nIAM_BUNDLED_APP=" + app +
                           "\nOIDC_ISSUER=https://login.example.invalid\nIAM_ORIGIN=https://iam.example.invalid\n"
                           "OIDC_CLIENT_ID=123\nOIDC_CLIENT_SECRET=" + "a"*30 +
                           "\nIAM_ZITADEL_TOKEN=" + "b"*64 + "\n" +
                           ("DIRECTORY=local\nOIDC_PKCE=1\n" if app=="hub" else "IAM_NATIVE=1\n"))
                file.write_text(content)
                file.chmod(0o600)
                with patch("builtins.input",side_effect=[domain, "", "", "login.example.invalid"]):
                    env = cli.new_env(app,"1.0.0",file)
                self.assertIn("OIDC_CLIENT_ID='123'",env)
                self.assertIn("IAM_BUNDLED='1'",env)
                file.chmod(0o644)
                with self.assertRaises(ValueError):
                    cli.settings.read_client(app,file,"https://"+domain)
                file.chmod(0o600)
                for bad in (content+"DOCKER_HOST=other\n", content+"APP_URL=other\n",
                            content.replace("a"*30, "$(echo unsafe)"), content.replace("APP="+app,"APP=event")):
                    file.write_text(bad)
                    with self.assertRaises(ValueError):
                        cli.settings.read_client(app,file,"https://"+domain)
