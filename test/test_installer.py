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
