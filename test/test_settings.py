"""Run from the updater checkout with python3 -B -m unittest discover -s test."""

import base64
import getpass
import io
import unittest
import warnings
from contextlib import contextmanager, redirect_stdout
from unittest.mock import patch

from installer import settings


@contextmanager
def fixture(app, port=""):
    """Stub a private terminal for the installer, leaving the rest of the CLI intact."""
    answers = [app + ".example.invalid", port, "", "https://id.example.invalid", ""]
    with (
        patch("sys.stdin.isatty", return_value=True),
        patch("builtins.input", side_effect=answers),
        patch("getpass.getpass", return_value="fake-client-credential"),
    ):
        yield


class SettingsTest(unittest.TestCase):
    def test_bundled_setup(self):
        for app in ("hub", "crm", "event", "helpdesk", "iam", "backups"):
            with self.subTest(app=app), fixture(app), redirect_stdout(io.StringIO()) as out:
                env = settings.collect(app)
                origin = f"https://{app}.example.invalid"
                self.assertEqual(env["APP_URL"], origin)
                self.assertEqual(env[app.upper() + "_PORT"], "8000" if app == "iam" else "3000")
                self.assertEqual(env["COMPOSE_FILE"], "compose.yaml:compose.postgres.yaml")
                self.assertEqual(
                    env["DATABASE_URL"],
                    f"postgres://{app}:{env['POSTGRES_PASSWORD']}@postgres:5432/{app}",
                )
                self.assertEqual(env["OIDC_CLIENT_ID"], app)
                self.assertEqual(env["OIDC_CLIENT_SECRET"], "fake-client-credential")
                self.assertNotIn(env["OIDC_CLIENT_SECRET"], out.getvalue())
                self.assertNotIn(env["POSTGRES_PASSWORD"], out.getvalue())
                redirects = {"iam": "/oidc/callback/", "event": "/auth/callback"}
                self.assertIn(
                    origin + redirects.get(app, "/api/auth/callback/oidc"), out.getvalue()
                )
                self.assertIn("superadmin", settings.instructions(app))
                if app == "event":
                    self.assertRegex(env["EVENT_LINK_KEY"], r"^[0-9a-f]{64}$")
                else:
                    self.assertGreaterEqual(len(env["AUTH_SECRET"]), 32)
                    self.assertNotEqual(env["AUTH_SECRET"], env["POSTGRES_PASSWORD"])
                    alt = b"-_" if app == "iam" else None
                    key = base64.b64decode(env["ENCRYPTION_KEY"], altchars=alt, validate=True)
                    self.assertEqual(len(key), 32)
                if app == "iam":
                    self.assertRegex(env["ENCRYPTION_KEY"], r"^[A-Za-z0-9_-]{43}=$")
                    self.assertRegex(env["HEALTHCHECK_TOKEN"], r"^[0-9a-f]{64}$")
                if app in ("hub", "helpdesk"):
                    self.assertEqual(env["DIRECTORY"], "local")

    def test_private_input_pipe_and_external_database(self):
        database = "postgresql://db:fake@db.example.invalid/app?sslmode=verify-full"
        issuer = "https://id.example.invalid/realms/staff/"
        answers = f"example.invalid\n9100\nexternal\n{database}\n{issuer}\napp\n$fake#client\n"
        with patch("sys.stdin", io.StringIO(answers)), redirect_stdout(io.StringIO()) as out:
            env = settings.collect("hub")
        self.assertEqual(env["DATABASE_URL"], database)
        self.assertNotIn("POSTGRES_PASSWORD", env)
        self.assertNotIn("COMPOSE_FILE", env)
        self.assertEqual(env["HUB_PORT"], "9100")
        self.assertEqual(env["OIDC_ISSUER"], issuer)
        self.assertEqual(env["OIDC_CLIENT_SECRET"], "$fake#client")
        self.assertNotIn("fake", out.getvalue())

    def test_reject_invalid_answers_without_echoing_them(self):
        domain = "app.example.invalid"
        for answers in (
            ["app.example.invalid/path"],
            [domain, "65536"],
            [domain, "", "other"],
            [domain, "", "external", "postgres://db:fake/db"],
            [domain, "", "", "http://id.example.invalid"],
            [domain, "", "", "https://fake@id.example.invalid"],
            [domain, "", "", "https://id.example.invalid?fake"],
            [domain, "", "", "https://id.example.invalid", "", "fake'\nADMIN=1"],
        ):
            with (
                self.subTest(answers=answers),
                patch("sys.stdin.isatty", return_value=False),
                patch("builtins.input", side_effect=answers),
                redirect_stdout(io.StringIO()) as out,
            ):
                with self.assertRaises(ValueError) as error:
                    settings.collect("crm")
                self.assertNotIn("fake", str(error.exception) + out.getvalue())

    def test_refuse_visible_terminal_input_for_client_secret(self):
        def echo(prompt):
            warnings.warn("Echo enabled", getpass.GetPassWarning)
            return "visible"

        with (
            fixture("crm"),
            patch("getpass.getpass", side_effect=echo),
            redirect_stdout(io.StringIO()),
            self.assertRaisesRegex(ValueError, "private terminal"),
        ):
            settings.collect("crm")
