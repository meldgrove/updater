"""Fresh installs only. Pipe one line per prompt or use a private terminal."""

import base64
import getpass
import os
import stat
import re
import secrets
import sys
import warnings
from urllib.parse import urlsplit

_ACCESS = {
    "hub": "Attempt sign-in once, then use Local assignments in docs/identity-and-access.md.",
    "crm": "Follow docs/staff-identity.md and set bootstrap.superadmin to true in the local mapping.",
    "event": "Use the staff command in docs/deployment.md. Set up mail before opening registration.",
    "helpdesk": "Review a local staff mapping as described in docs/identity-and-access.md.",
    "iam": "Review a local staff mapping as described in docs/authentication.md.",
    "backup": "Review a local administrator mapping as described in docs/configuration.md.",
}


def instructions(app: str) -> str:
    return (
        "Point the HTTPS reverse proxy at the chosen loopback port. Back up .env privately.\n"
        "Verify the first superadmin's subject with the sign-in provider. " + _ACCESS[app]
    )


def _ask(label: str, default: str = "", *, secret: bool = False) -> str:
    prompt = label + (f" [{default}]" if default else "") + " > "
    if secret and sys.stdin.isatty():
        with warnings.catch_warnings():
            warnings.simplefilter("error", getpass.GetPassWarning)
            try:
                value = getpass.getpass(prompt)
            except getpass.GetPassWarning:
                raise ValueError("A private terminal is required for credentials.") from None
    else:
        value = input(prompt)
    value = value or default
    if (
        not value
        or not value.isprintable()
        or value != value.strip()
        or "'" in value
        or "\\" in value
    ):
        raise ValueError(
            f"{label} requires a single line without surrounding spaces, quotes (') or backslashes."
        )
    return value


def _url(value: str, *, database: bool = False) -> str:
    # Never include the input in a parsing error. Database URLs can contain a password.
    try:
        url = urlsplit(value)
        if url.hostname and url.port != 0 and not re.search(r"[\s#]", value):
            if database:
                if url.scheme in ("postgres", "postgresql") and url.path.strip("/"):
                    return value
            elif url.scheme == "https" and url.username is None and "?" not in value:
                return value
    except ValueError:
        pass
    if database:
        raise ValueError("Enter a PostgreSQL connection URL with a host and database name.")
    raise ValueError("Enter the HTTPS issuer URL without credentials, query or fragment.")


BUNDLED_ORIGIN = r"https://(?:[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}"


def read_client(app, path, origin):
    """Treat the handoff as data, never a shell or Compose program."""
    problem = "Use the private, unmodified file for this app from the IAM installer."
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as source:
        info = os.fstat(source.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_mode & 0o077 or info.st_nlink != 1 or info.st_size > 4096:
            raise ValueError(problem)
        raw = source.read(4097)
    if not raw.isascii() or len(raw) > 4096:
        raise ValueError(problem)
    values = {}
    for line in raw.decode().splitlines():
        key, sep, value = line.partition("=")
        if not sep or key in values:
            raise ValueError(problem)
        values[key] = value
    expected = {"IAM_BUNDLED": "1", "APP_URL": origin, "IAM_BUNDLED_APP": app}
    if app == "hub":
        expected.update(DIRECTORY="local", OIDC_PKCE="1")
    elif app == "crm":
        expected.update(IAM_NATIVE="1")
    else:
        raise ValueError(problem)
    fields = {"OIDC_ISSUER": BUNDLED_ORIGIN, "IAM_ORIGIN": BUNDLED_ORIGIN, "OIDC_CLIENT_ID": r"[0-9]{1,32}",
              "OIDC_CLIENT_SECRET": r"[A-Za-z0-9._~-]{24,}", "IAM_ZITADEL_TOKEN": r"[a-f0-9]{64}"}
    if (set(values) != set(fields) | set(expected)
            or any(values[k] != v for k, v in expected.items())
            or any(not re.fullmatch(pattern, values[k]) for k, pattern in fields.items())
            or len({origin, values["IAM_ORIGIN"], values["OIDC_ISSUER"]}) != 3
            or values["IAM_ZITADEL_TOKEN"] == values["OIDC_CLIENT_SECRET"]):
        raise ValueError(problem)
    return values


def collect(app: str, handoff=None) -> dict[str, str]:
    if app not in _ACCESS:
        raise ValueError("Unknown Meldgrove app.")
    domain = _ask("Public domain").lower().removeprefix("https://").removesuffix("/")
    label = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
    if len(domain) > 253 or not re.fullmatch(rf"{label}(?:\.{label})+", domain):
        raise ValueError("Enter a domain such as app.example.invalid without a port or path.")
    origin = "https://" + domain
    port = _ask("Host port on 127.0.0.1", "8000" if app == "iam" else "3000")
    if not re.fullmatch(r"[1-9][0-9]{0,4}", port) or int(port) > 65535:
        raise ValueError("Choose a port from 1 to 65535.")
    values = {"APP_URL": origin, f"{app.upper()}_PORT": port}

    database = _ask("PostgreSQL (bundled or external)", "bundled")
    if database == "bundled":
        password = secrets.token_hex(32)
        values.update(
            COMPOSE_FILE="compose.yaml:compose.postgres.yaml",
            POSTGRES_PASSWORD=password,
            DATABASE_URL=f"postgres://{app}:{password}@postgres:5432/{app}",
        )
    elif database == "external":
        database_url = _ask("Private URL of an empty PostgreSQL database", secret=True)
        values["DATABASE_URL"] = _url(database_url, database=True)
    else:
        raise ValueError("Choose bundled or external PostgreSQL.")

    if handoff:
        client = read_client(app, handoff, origin)
        print(f"Connect {origin} to {client['IAM_ORIGIN']} with sign-in at {client['OIDC_ISSUER']}.")
        if _ask("Verify the addresses independently and enter the sign-in domain") != client["OIDC_ISSUER"][8:]:
            raise ValueError("Sign-in domain did not match.")
        values.update(client)
    else:
        callback = {"iam": "/oidc/callback/", "event": "/auth/callback"}.get(
            app, "/api/auth/callback/oidc"
        )
        print(
            f"Register a confidential OpenID Connect client with PKCE. Redirect URI {origin}{callback}"
        )
        if app == "iam":
            print(f"Post-logout redirect URI {origin}/login/")
        if app == "hub":
            print(f"Back-channel logout URL {origin}/api/auth/backchannel-logout")
        values.update(
            OIDC_ISSUER=_url(_ask("Exact HTTPS issuer URL")),
            OIDC_CLIENT_ID=_ask("Client ID", app),
            OIDC_CLIENT_SECRET=_ask("Client secret", secret=True),
        )
    if app == "event":
        values["EVENT_LINK_KEY"] = secrets.token_hex(32)
    else:
        encode = base64.urlsafe_b64encode if app == "iam" else base64.b64encode
        values["ENCRYPTION_KEY"] = encode(secrets.token_bytes(32)).decode("ascii")
        values["AUTH_SECRET"] = secrets.token_hex(32)
    if app == "iam":
        values["HEALTHCHECK_TOKEN"] = secrets.token_hex(32)
    if app in ("hub", "helpdesk"):
        values["DIRECTORY"] = "local"
    return values
