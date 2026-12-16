# Meldgrove Updater

The updater runs as a service in a self-hosted Meldgrove app's
`compose.yaml`. It checks the registry for updates hourly by default.
On a Linux server a systemd unit handles the deployment. On a platform
such as Coolify the updater calls the deploy link. The app's superadmins
choose the update mode and can start an installation from the app.

```text
release ─► ghcr.io/meldgrove/app:0.2.1
updater: hourly, which versions are newer? ─► cooldown over, window open?
  ─► Server:  request in the volume /trigger ─► systemd unit: 0.2.1 into .env, pull,
              docker compose up --wait, back to the version before if it is not healthy
  ─► Coolify: POST deploy link ─► Coolify redeploys the image tag
app (superadmins): update button, Updates settings ─► updater API on the Compose network
```

The updater needs no access to Docker: only to the registry, GitHub (release
notes, commit and ancestry checks), Sigstore's TUF repository ([Signatures](#signatures)), and the deploy
link or its volume. It is one Go program and runs as `nobody`.

## Guided installation

On Debian or Ubuntu with systemd, Docker Engine, Docker Compose 2.24 or
later, Python 3.10+, curl and Git, use the launcher from a trusted app
release. Run it in the app folder on the Docker host. For example, in
the Hub checkout:

```sh
sudo ./meldgrove install hub
sudo ./meldgrove check hub
```

The same commands take `crm`, `event`, `helpdesk`, `iam` or `backup`.
The launcher downloads the two installer files from a fixed revision,
checks both SHA-256 hashes and caches them under `/var/cache/meldgrove`.
The launcher checks the hashes again on every run. Only use a trusted
directory where other users cannot change the launcher or Compose files.

- **Install** is for a new project with an empty database. A final release
  tag at the checkout selects the image version. Without a tag, supply the
  exact version matching these files at the prompt or with `--version`.
  The prompts cover the domain, port, PostgreSQL and OpenID Connect.
  The command writes a private `.env` with fresh secrets, starts the whole
  stack, verifies and runs the [host setup](#debian-and-similar-systems),
  and checks automatic Stable updates. It refuses to overwrite an existing
  installation. Finish HTTPS, first superadmin access and backups using
  the app guide. The installer never assigns roles.
- **Check** reads the live service and the host watcher. It checks the
  private port, an unauthenticated refusal, an authenticated request from
  the app, the installed version and a successful release lookup. It
  does not request an install or change the selected mode.
- **Repair** an existing server installation with
  `sudo ./meldgrove repair hub`. Use the original Compose directory and
  project with the running version pinned in `.env`. Stop competing
  deployment tools first. Repair can restart the web service and updater,
  fill a missing updater token and enable the watcher. Keep the existing
  trigger volume to retain the selected mode. A new volume starts on Stable.
  If startup failed after saving `.env`, correct the reported problem,
  start the stack with `docker compose up -d --wait`, then run repair.

For a platform deploy hook, follow [Coolify](#coolify). For another
installation method see [managing updates separately](#managing-updates-yourself).

### Bundled IAM with ZITADEL

For a new installation with its own sign-in service, follow the bundled
installation guide in the matching IAM release. Use its trusted checkout
without an existing `.env`. Run as a regular user with access to the local
Docker Engine at `/var/run/docker.sock`. This access grants control of the
host. Use a private account and protect the checkout from other writers.

Prepare the IAM configuration JSON with the first administrator email,
the six app origins, the sign-in origin, the pinned IAM version and two
free loopback ports. Choose a new state directory outside the checkout.
Its parent must already exist. Use paths without symbolic links.

```sh
./meldgrove bundled iam install "$HOME/iam-state" "$HOME/iam-config.json"
# Configure HTTPS for IAM and sign-in, then use a private terminal.
./meldgrove bundled iam first "$HOME/iam-state"
```

The installer creates private state containing credentials. Protect it
and follow the IAM backup and recovery guide. Keep the enrollment code
out of logs. Run these commands from the same checkout as needed.

```sh
./meldgrove bundled iam start "$HOME/iam-state"
./meldgrove bundled iam rotate "$HOME/iam-state"
```

`start` starts the existing installation. `rotate` renews service credentials
and briefly stops sign-in. Schedule rotation before the credentials expire.
The launcher checks the pinned installer files under `~/.cache/meldgrove`
and runs the IAM release's installer with a clean environment. This path
leaves the systemd updater and existing app installations alone.

### Disposable ZITADEL pilot

Run the passkey walkthrough on a disposable Linux desktop with a fresh,
trusted IAM checkout that includes the pilot and a launcher with the
`pilot` command. Use Node.js 26, npm, OpenSSL, Python 3.10+, curl,
Docker Compose and access to the local Docker Engine socket at
`/var/run/docker.sock`. Run as a regular user in the IAM checkout.

```sh
(cd tests/browser && npm ci && ./node_modules/.bin/playwright install chromium)
./meldgrove pilot iam --review
```

Press Enter at each pause. Finish within 15 minutes of the administrator
signing in. Omit `--review` to run unattended. The launcher checks its
installer files under `~/.cache/meldgrove`. The IAM runner starts a fresh
Compose project with pinned ZITADEL and Login V2 images, loopback ports
and empty databases. It checks enrollment, single sign-on, recovery and
access removal with synthetic accounts and virtual passkeys. The runner
tears down the project on exit.

The pilot refuses an existing `.env` and ignores exported image overrides.
It leaves the server installation, sign-in settings and host watcher alone.

## Automatic updates

Each installation remembers one choice in the updater volume. Superadmins
can change it in the app's Updates settings. The command
`docker compose exec updater updater channel` shows it. Add a mode after
`channel` to change it. Saving a mode never installs an update.

- **Stable** (`stable`, default) installs final releases in the current
  series after the cooldown. Apps default to three days.
- **Unstable** (`unstable`) installs the newest eligible release candidate
  or newer final release. Candidates may include experimental features.
- **main** (`main`) follows signed development builds of the current
  commit on `main` after CI passes. Use it for development.
- **Manual only** (`manual`) still checks for updates. An installation
  needs an explicit request, even after **Check now**.

Unstable and main install at the next successful check without a cooldown.
All automatic modes respect the configured installation window. No mode
automatically installs an older version or moves to a new series.
One-time installs leave the selected mode unchanged.

The current [host setup](#debian-and-similar-systems) supports all four
choices. [Coolify](#coolify) and older version-pinning hosts support only
Stable and Manual. A deploy link can only redeploy its configured tag.
If a host loses support for the selected mode, automatic updates pause
until support returns or a superadmin changes the selection.

A saved legacy Preview setting becomes Stable. The updater cancels
unclaimed legacy automatic requests and keeps tracking jobs that the
host has already taken. Existing previews stay installed. A deployment
that follows `:preview` needs a switch to an appropriate version in its
deployment settings.

Meldgrove apps start a new series when a release needs manual steps: the next
minor version below 1.0.0 (0.3 → 0.4), the next major version from 1.0.0
(1 → 2). Features and fixes come within the series. On Stable, a release of a
new series is shown in the app as needing upgrade steps and never installs on
its own: take its steps, then install it from the app (or with
`docker compose exec updater updater install 0.4.0`).

## One-time builds

Superadmins can confirm a single experimental **Unstable** release or a
development build of **main**. Both may contain untested features. Review
the changes, upgrade steps and recovery instructions before installing.
The one-time choice leaves the automatic update setting unchanged.

- Unstable requires a published GitHub prerelease tagged `vX.Y.Z-rc.N`.
  The tag must resolve to the commit in the image.
- Main requires an image tagged `X.Y.Z-main.N` built for the current
  `main` commit. If CI has not yet produced a signed image for that commit,
  the updater offers no main build. Old `X.Y.Z-preview.N` builds are
  recognised as installed builds of main only.
- Each build must be newer than the installed version. Its digest must
  have a valid attestation from Meldgrove's release workflow for the
  app's repository. The signed version, source, full revision and creation
  time must match the expected image metadata. The updater repeats the
  lookup at confirmation. `--unsigned` cannot bypass these checks.

These choices require a server with `VERSION_VARIABLE` and the current
[host setup](#debian-and-similar-systems). Update the running updater and
run the setup again to enable them. A platform deploy link cannot pin these
builds. The server pulls by digest and stores `VERSION@sha256:DIGEST` in
the app's version variable in `.env`. Compose keeps the approved digest
even if someone moves the version tag. A failed start restores the previous
value, including its digest.

Automatic Unstable and main updates, and the return to Stable after a
development build, require signed images. The updater checks that the
target commit equals or descends from the installed commit. It verifies
the references again before requesting deployment. A development build
must be pinned by version and digest.

Automatic main installs also require the signed image index annotation
`io.meldgrove.upgrade-base`. The value `none` means there are no new
operator steps since the last final release. A full commit SHA marks
the last change requiring operator action. That commit must already be
included in the installed image. A missing or unverifiable marker leaves
the build available for explicit review and a one-time installation.

Unknown compatibility leaves the build pinned. When migrating a legacy
Preview, record the exact installed version and digest before changing the
deployment and pin both in the version variable. A floating tag alone
cannot identify the installed changes.

## Modes

| Mode | When | Who picks the version |
| --- | --- | --- |
| Server (`host`) | the [host setup](#debian-and-similar-systems) watches the volume, and `VERSION_VARIABLE` is set | the updater chooses a release and the server writes it to `.env` |
| Platform | `DEPLOY_HOOK_URL` is set ([Coolify](#coolify)) | the image tag set on the platform |
| Off | neither | nothing installs; the app still shows new releases |

## Settings

Meldgrove apps already contain the service. For another app, add it to
`compose.yaml`:

```yaml
x-image: &image ghcr.io/example/app:${APP_VERSION_TAG:?}

services:
  updater:
    image: ghcr.io/meldgrove/updater:0.3
    restart: unless-stopped
    environment:
      IMAGE: *image
      VERSION_VARIABLE: APP_VERSION_TAG
      # The app sends the same token (its own setting, e.g. UPDATER_TOKEN).
      API_TOKEN: ${UPDATER_TOKEN:-}
      COOLDOWN: ${UPDATE_COOLDOWN:-3d}
      WINDOW: ${UPDATE_WINDOW:-}
      TZ: ${TZ:-UTC}
    volumes:
      - updater:/trigger

volumes:
  updater:
```

On a platform with a deploy link, such as Coolify, also set `DEPLOY_HOOK_URL`
and `DEPLOY_HOOK_TOKEN` ([Coolify](#coolify)).

| Setting | Meaning |
| --- | --- |
| `IMAGE` | The image reference the app runs, as in its `image:` line. Development builds include their version and full digest. |
| `VERSION_VARIABLE` | The variable in `.env` that holds the app's version. On a server, the host setup writes each version it installs there. Without it, only a platform deploy link can install updates. |
| `DEPLOY_HOOK_URL` | The platform's deploy link. Empty: the server installs, if its host setup watches `/trigger`; otherwise nothing installs. |
| `DEPLOY_HOOK_TOKEN` | Bearer token for the deploy link, if the platform needs one. |
| `COOLDOWN` | In Stable mode, a release installs once it has been out this long (from its GitHub release date, or from when the updater first saw it): `3d`, `12h`, `30m`, or seconds. Default `0`. |
| `WINDOW` | Install automatically only between two times of day, such as `02:00-05:00`, in the time zone `TZ`. Installs from the app ignore it. |
| `TZ` | Time zone of `WINDOW`, such as `Europe/Berlin`. Default UTC. |
| `REGISTRY_USERNAME`, `REGISTRY_PASSWORD` | Only for a private image: a user and a token that may read it. |
| `GITHUB_TOKEN` | Only for release notes of a private repository. |
| `CHECK_INTERVAL` | Seconds between checks. Default 3600. |
| `LISTEN` | Address of the API, default `:8080`; `off` switches it off. |
| `API_TOKEN` | The token the app sends with every API request ([The app's update button](#the-apps-update-button)), such as the output of `openssl rand -base64 32`. Spaces around it do not count, as in the apps. Empty (or only spaces): the API takes requests from anything that reaches it. |

### Debian and similar systems

On a server that runs the app with Docker Compose and systemd, such as Debian
or Ubuntu, the server installs the releases itself. Keep
`UPDATE_DEPLOY_HOOK_URL` empty and the settings in `.env` next to
`compose.yaml`. Then, as root in the app's folder:

```sh
docker compose up --detach --pull always
docker compose run --rm -T --pull always updater host-setup > updater-setup.sh
sh updater-setup.sh
```

The second line writes the setup script from the updater's image; read it
before you run it as root. It installs `meldgrove-updater-<project>.path` and
`.service` in `/etc/systemd/system` and their deploy script
`/usr/local/lib/meldgrove-updater/deploy-2` (`<project>` is the Docker Compose
project, by default the folder's name; apps on the server that still run
updater 0.1 keep their `deploy`). The deploy script runs as root but never
touches the updater's volume: it takes the request and reports back with
`docker exec`, as the updater's own user. For each installation it:

1. takes the version from the updater's request (it accepts nothing but a
   version number, and the image's digest) and the image repository and
   `VERSION_VARIABLE` from the updater's own configuration;
2. pulls the image (and the updater's, and the
   [backup agent](https://github.com/meldgrove/backup-agent)'s when the app
   has the `backup-agent` service); when the request names the image whose
   [signature](#signatures) the updater checked, the pulled image must be
   that one, or nothing changes;
3. dumps the database ([Before each installation](#before-each-installation));
4. saves `.env` and writes the version to `VERSION_VARIABLE`;
5. runs `docker compose up --detach --wait`: migrations first, then the app,
   until every service is healthy (at most 15 minutes);
6. when that fails, puts `.env` back and starts the version before, and
   reports why to the updater, which shows it in the app and does not try
   that version again on its own;
7. removes older images of the app, keeping the new version and the one
   before.

- Each installation: `journalctl -u meldgrove-updater-<project>.service`.
- It installs images, not files: a changed `compose.yaml` reaches the server
  when you update the folder (`git pull`).
- A private image: sign in as root (`docker login ghcr.io`); the unit pulls
  as root.
- Run the setup again after an updater release that changes it; it replaces
  the deploy script.
- Switch it off: `sh updater-setup.sh remove`.

#### Before each installation

Before it changes anything, the deploy script dumps the app's database with
the image of the [backup agent](https://github.com/meldgrove/backup-agent) it
has just pulled (`backup-agent dump-database`), when the app has the
`backup-agent` service. When that pull fails, the image on the server dumps. Only servers do this; on a platform such as Coolify,
the platform deploys.

- The dump is
  `/var/backups/meldgrove-updater/<project>/<project>-<version before>-<UTC time>.dump`,
  readable only by root. The two newest stay; older ones are deleted.
- When the dump fails, or Docker Compose cannot list the app's services,
  nothing is installed: the version before keeps running, and the app says
  why.
- When the installation fails or goes back to the version before, the
  message in the app starts with the dump's path. Going back restores
  `.env` and the images, not the database: migrations that ran stay. The
  journal names each dump.
- `UPDATE_BACKUP=off` in `.env` installs without a dump. Apps without the
  `backup-agent` service install without one too.
- Host setups written by updater 0.2.3 or older take no dump. To get it,
  write and run the setup again, as root in the app's folder:

  ```sh
  docker compose run --rm -T --pull always updater host-setup > updater-setup.sh
  sh updater-setup.sh
  ```

To restore a dump, as root in the app's folder:

1. Stop the app's services, but not its database, such as
   `docker compose stop web worker`.
2. Restore the dump with the agent image's `pg_restore` and `psql`:

   ```sh
   docker compose run --rm -T --no-deps --entrypoint sh backup-agent -c '
     pg_restore --clean --if-exists --no-owner --file=/tmp/restore.sql &&
     psql --dbname="$DATABASE_URL" --single-transaction --set=ON_ERROR_STOP=1 --quiet --output=/dev/null \
       --command="SET client_min_messages = warning; DROP SCHEMA public CASCADE;
         CREATE SCHEMA public AUTHORIZATION pg_database_owner; GRANT USAGE ON SCHEMA public TO PUBLIC;" \
       --file=/tmp/restore.sql' < /var/backups/meldgrove-updater/<project>/<dump>
   ```

   It empties the schema `public`, so tables that the newer version added
   go as well, then restores the dump; all in one transaction. When anything
   fails, the database stays as it was. It needs PostgreSQL 15 or newer and
   a `DATABASE_URL` whose user owns the database.
3. Start the version that wrote the dump, the one in its name:
   `docker compose up -d`. After a rollback, `.env` names it already;
   otherwise set the version variable in `.env` back to it first, or the
   newer version migrates the database again.

**From updater 0.1:** the old host setup can no longer install updates.
Update the app's folder to a release with version pinning, set
`VERSION_VARIABLE` in the updater service, run
`docker compose up -d`, and run the three lines above again.

### Coolify

Meldgrove apps are made for a server; on Coolify they run from their
`compose.coolify.yaml`, which adds `DEPLOY_HOOK_URL` and `DEPLOY_HOOK_TOKEN`
(from `UPDATE_DEPLOY_HOOK_URL` and `UPDATE_DEPLOY_HOOK_TOKEN`) to the
`updater` service. Coolify pulls the images whenever it deploys. The image
tag should follow a series such as `0.3`. With `latest` the updater still
skips releases in a new series, but a separate platform deployment can
pull them. Disable other automatic redeployments to keep one update policy.

1. Under Settings > Advanced, turn on API Access if it is off.
2. Under Keys & Tokens > API Tokens, create a token with only the `deploy`
   permission; clear `read`. Coolify shows it only once.
3. Open the app's resource, select Webhooks, and copy Deploy Webhook. It looks
   like `https://coolify.example.org/api/v1/deploy?uuid=<resource>&force=false`.
4. In the resource's environment variables, set `UPDATE_DEPLOY_HOOK_URL` to
   the webhook and `UPDATE_DEPLOY_HOOK_TOKEN` to the token. Deploy once by
   hand.

Another platform that redeploys on a `POST` to a link works the same way, if
its deployments pull the images again. Set `DEPLOY_HOOK_TOKEN` only when it
expects `Authorization: Bearer <token>`, and use an `https://` link: the
updater does not follow redirects, and the token travels with every call.

## Managing updates yourself

Without a host setup and without a deploy link, the updater's mode is `off`:
nothing installs, and the app still shows new releases to its admins.

- Pin an exact version in `.env`, such as `HELPDESK_VERSION=0.3.1`, so that
  nothing changes until you change it.
- To update by hand: read the release notes and dump the database; go on
  only when the dump succeeds. Then set the new version in `.env` and run
  `docker compose up -d --pull always`.

  ```sh
  (umask 077 && rm -f before.dump && docker compose run --rm -T --no-deps backup-agent dump-database > before.dump)
  ```
- A tool such as Renovate or Dependabot in your own infrastructure
  repository can propose each new version as a pull request.
- Read the release notes before a new series (0.3 → 0.4, 1 → 2): it needs
  upgrade steps.

## Signatures

Before it installs a version, the updater checks that Meldgrove's release
workflow built its image. The
[release workflow](https://github.com/meldgrove/.github#release-workflow)
that every Meldgrove repository shares signs a provenance attestation for
each image of a public repository (SLSA provenance, signed in GitHub Actions
through Sigstore's public-good instance, stored next to the image on GHCR).
The updater verifies it with [sigstore-go](https://github.com/sigstore/sigstore-go),
with the policy of
`gh attestation verify oci://IMAGE:VERSION --repo meldgrove/<app> --signer-repo meldgrove/.github`:

- the attestation is SLSA provenance for the image's digest;
- its certificate comes from GitHub Actions
  (`https://token.actions.githubusercontent.com`) for the workflow
  `https://github.com/meldgrove/.github/.github/workflows/release.yml` (any
  ref), and names the same repository as the installed image, such as
  `https://github.com/meldgrove/handbook`;
- the image at that digest names the version that is installed
  (`org.opencontainers.image.version`): the signature covers the image, not
  its tag, so the tag `0.2.5` pointing to the signed image of `0.2.1` is
  refused.

**When it applies:** no setting. When the installed image carries a valid
attestation of the release workflow, every version after it must carry one
for the same repository; `signature` in the Status is `"required"`, and the
updater keeps that in its volume, so an attestation removed later does not
switch the check off. When the installed image carries none (an app whose
repository is private; an own build; releases signed before
the shared release workflow), nothing is checked, and `signature` is
`"not-signed"`.

**When an update does not pass:**

- Its signature does not verify, comes from another workflow or another
  repository, or its image names another version: it is not installed and
  counts as failed, like a failed installation. It does not install again
  automatically; a newer version does. The message says why, such as
  `0.2.5 was not installed: its signature is not from Meldgrove's release
  workflow for meldgrove/handbook (…). Ask the maintainers.`
- Its image carries no attestation: the release workflow publishes an image
  before it attests it, so for up to a minute a new version has none.
  Nothing installs, the Status `error` says why, and the updater looks again
  within a minute.
- The check cannot run (registry, Sigstore's TUF repository, a bundle format
  this updater does not know): nothing installs, the Status `error` says
  why, and the next check tries again. The updater never installs unchecked
  because a lookup failed.

**What it reads:** the attestation from the registry, with the same
sign-in (the referrers API, or on GHCR the tag `sha256-<hex>`), and
Sigstore's trusted root through TUF from `https://tuf-repo-cdn.sigstore.dev`,
starting from the root of trust built into sigstore-go. The TUF metadata is
cached in the volume (`/trigger/sigstore`) and read again once a day; when
the TUF repository does not answer, the cache serves while it is valid
(about a week). A server whose outgoing connections are limited needs
`tuf-repo-cdn.sigstore.dev` besides the registry.

**On a server,** the request names the digest whose signature was checked
(`digest=sha256:…`), and the deploy script installs only that image: when
the pulled image is another one, the installation fails with "its tag moved
after the check" before it dumps the database or changes `.env`; Docker
Compose then starts the image it checked without pulling the tag again, also
for a service with `pull_policy: always`. Servers
get this when their host setup is written again from updater 0.2.5 or later
(as root in the app's folder):

```sh
docker compose run --rm -T --pull always updater host-setup > updater-setup.sh
sh updater-setup.sh
```

Older version-pinning scripts ignore the digest and pull the exact version
tag. Refresh the host setup to enable digest checks. A platform such as
Coolify pulls its own tag. The updater checks the image just before calling
the deploy link, but the tag can still move before the platform pulls it.

**What it protects against:** an image tag overwritten or added on GHCR
outside the release workflow, for example with a leaked token that may
write packages. **What it does not:** a compromised release workflow or
repository (the workflow signs what it builds); the moment between the check
and the pull on a platform; an installed image whose attestation was
removed before updater 0.2.5 first looked at it.

**Way out, for the server's operator only:** to install one version without
the check, run in the app's folder

```sh
docker compose exec updater updater install --unsigned 0.2.5
```

The exception applies once to the named Stable version. Development
builds, automatic Unstable installs and the return to Stable always
require signatures. Only a shell on the server can grant this exception.
If the check wrongly refuses every version, update the updater itself.
The server pulls its image only during an installation, so an
updater that installs nothing would otherwise stay:

```sh
docker compose pull updater && docker compose up -d updater
```

**Check one image** with the same policy; exit code 0 when it passes:

```sh
docker run --rm ghcr.io/meldgrove/updater:0.3 verify-image ghcr.io/meldgrove/handbook:0.2.3 --repo meldgrove/handbook
# signed: ghcr.io/meldgrove/handbook:0.2.3 (sha256:22f0…) is 0.2.3, signed by Meldgrove's release workflow for meldgrove/handbook (…/release.yml@b021c42…).
```

`IMAGE@sha256:…` checks a digest; without `--repo`, the line names the
repository. A tag that is a version must point to the signed image of that
version. `REGISTRY_USERNAME` and `REGISTRY_PASSWORD` sign in to a private
registry.

## Your own build

A fork that publishes its own images can use the updater unchanged:

- `IMAGE` points at its registry, such as `ghcr.io/example/app:${APP_VERSION}`
  (HTTPS; plain HTTP only on `localhost`). `REGISTRY_USERNAME` and
  `REGISTRY_PASSWORD` sign in to a private registry.
- Stable releases use image tags `X.Y.Z` and matching OCI version metadata.
  `IMAGE` may follow a series such as `0.3` or `latest`.
- The image's OCI annotations (on the image index, or as labels of the
  image) describe a version: `org.opencontainers.image.version` (the version
  behind a tag such as `0.3` or `latest`), `.revision` (the commit),
  `.created` (the date the app shows, unless a GitHub Release has one) and
  `.source` (the repository).
- When `.source` is a GitHub repository, the release notes are its GitHub
  Release `vX.Y.Z`. `SOURCE` names another repository; `GITHUB_TOKEN` reads a private
  one.
- Its images carry no signature of Meldgrove's release workflow, so the
  updater checks none ([Signatures](#signatures)).

## The app's update button

Apps reach the updater at `http://updater:8080` on the Compose network. With
`API_TOKEN` set, every request but `GET /healthz` needs it as
`Authorization: Bearer <token>`; others get `401`. Give the app the same
token. Without `API_TOKEN`, the API takes requests from anything that
reaches it, and the updater says so in its log. Never publish its port. Only
superadmins see the update button. Apps must enforce that role on the
server for all four routes before calling the API. The commands
`updater status`, `install` and `channel` in the container send the token
themselves. `apiToken` in the Status says whether
the API requires the token, so the app can warn superadmins when it is missing.

| Request | Answer |
| --- | --- |
| `GET /v1/status` | `200` Status (no network calls) |
| `POST /v1/check` | checks now (up to 30 s), then `200` Status |
| `POST /v1/install` `{"version": "0.2.1"}` | `202` Status (within 8 s, also while a deploy link still answers); `409` when the version is not offered, an installation runs, or nothing can install |
| `POST /v1/channel` `{"channel": "stable"}` | `200` Status after saving, `409` for an unsupported mode or while installing |
| `GET /healthz` | `200 ok` |

Offer only the values in `channels` when `channelLocked` is null. An empty
list means no mode can be selected. Older updaters omit `channels` and
cannot accept the new choices. Show the saved `channel` separately from
the source of the installed image. A saved mode can be temporarily
unavailable if the host setup changes. Only the selected automatic offer
can have a scheduled `installsAt` time.

For a one-time build, show the selected version, revision and warning,
ask for confirmation, then send all three values from that exact offer.
An older client sending just the version cannot install it. A changed
or unverifiable build returns `409`. Fetch a fresh status and confirm
the new selection. An example `POST /v1/install` request follows.

```json
{
  "source": "main",
  "version": "0.2.1-main.8",
  "digest": "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}
```

For a release candidate use `"source": "unstable"`, its `X.Y.Z-rc.N`
version and its digest. The server command is
`docker compose exec updater updater install --source main VERSION DIGEST`
or the same command with `unstable`.

Errors use `{"error": "<sentence for admins>"}`. The status includes the
following fields even when a server cannot install one-time builds.

```ts
type Channel = "stable" | "unstable" | "main" | "manual";

type Status = {
  updater: string;                        // version of the running updater
  mode: "host" | "platform" | "off";
  channel: Channel;
  channels: Channel[];                   // [] while off
  channelLocked: string | null;           // why the channel cannot be changed here
  installed: string | null;               // e.g. "0.2.0", "0.2.1-preview.3"
  installedSource: "stable" | "unstable" | "main" | null;
  canInstallAttention: boolean;          // this host can install an exact Stable release in a new series
  manualSources: boolean;                // this host can pin one-time builds
  automaticBlocked: string | null;       // why a safety check paused updates
  main: Build | null;                    // null when no build can be verified
  unstable: Build | null;
  available: Update | null;              // Stable only
  attention: Update | null;               // Stable: a new series, needs upgrade steps
  installing: { version: string; startedAt: string; manual: boolean;
                stage: "requested" | "pulling" | "backing-up" | "starting" | "rolling-back" | "deploying" } | null;
  last: { version: string; result: "installed" | "failed" | "rolled-back" | "accepted";
          message: string | null; finishedAt: string } | null;
  checking: boolean;
  checkedAt: string | null;
  error: string | null;                   // why the last check failed
  automatic: boolean;                     // false when off or in Manual mode
  cooldown: string | null;                // Stable mode only, e.g. "3d"
  window: string | null;                  // e.g. "02:00-05:00"
  timezone: string;
  apiToken: boolean;                      // API_TOKEN is set: the API requires it
  signature: "required" | "not-signed" | null; // updates must be signed (since 0.2.5); null: not known yet
};

type Update = {
  version: string;                        // exact version tag
  preview: boolean;                      // true on main and unstable only
  publishedAt: string | null;
  url: string | null;                     // release notes or changes
  notes: string[];                        // change titles, newest first, at most 15
  changes: number;
  installsAt: string | null;              // automatic install; null: not automatically
  failed: string | null;                  // why installing it failed before
};

type Build = Update & {
  source: "main" | "unstable";
  digest: string;                        // sha256 and 64 hex digits
  revision: string;                      // 40 hex digits
  publishedAt: string;                   // main build time, or prerelease date
  preview: true;
};
```

The updater keeps its state in its volume (`/trigger/state.json`), so a
running installation and earlier failures survive the new
containers of each deployment.

## Check it

The updater's log says what it does:

```text
Updater 0.3.1 watches ghcr.io/meldgrove/logbook:0.2.3 every 3600s.
On Stable, a release installs once it has been out for 3d.
The host deploys: it watches /trigger.
The host writes the selected version to LOGBOOK_VERSION.
Asking the host to install 0.2.4.
0.2.4 is installed.
```

- `docker compose exec updater updater status` prints the status as the app
  sees it.
- `docker compose run --rm updater check` prints the digest the tag points to
  now, or why it cannot read it.
- `docker compose run --rm updater verify-image IMAGE` checks an image's
  signature ([Signatures](#signatures)).

## Good to know

- **Backups:** an unattended update runs database migrations without anyone
  watching. Schedule backups first, as the app's deployment docs describe.
  Going back to the version before after a failed start does not undo
  migrations that succeeded; on a server, the dump taken before the
  installation does ([Before each installation](#before-each-installation)).
- **Cooldown:** security fixes wait as well; install them from the app at
  once. An installation without cooldown runs each release first.
- **Window:** the app is unavailable while it restarts. A window such as
  `02:00-05:00` keeps automatic installs out of working hours; `22:00-02:00`
  spans midnight.
- **Failures:** a version that did not install is not installed again
  automatically; a newer one is. If no server picks up a request within 10
  minutes, the updater takes it back and asks again at the next check. With
  a platform, the updater only knows that the deploy link accepted the call;
  the platform's notifications report failed deployments.
- **Privileges:** the updater runs as `nobody` without the Docker socket. Its
  token can only start deployments. On a server, the systemd unit runs the
  deploy script as root; the updater can only ask it to install a version of
  the app's own image.

## Development

The app launchers come from `installer/export.sh <reviewed commit>`.
Run it in this repository, save its output as `meldgrove` in each app,
make it executable and pin the same commit in the app CI checkout of
this repository. Run `python3 -B -m unittest discover -s test` here.
App CI runs `test/guided.py` on a disposable Linux runner with the app
image, PostgreSQL, a local registry and systemd. The test removes its
own updater container and checks that repair preserves Manual only.


```sh
go test ./...            # unit tests (Go 1.27; or in docker run golang:1.27-alpine); signatures from testdata/
test/run.sh              # end to end against a local registry (Docker)
sudo test/host.sh        # the host setup with systemd: installs, rollbacks, update modes
```

## Releases

Maintainers release through Actions > Release > Run workflow, with the
[release workflow](https://github.com/meldgrove/.github#release-workflow) that
every Meldgrove project shares: patch, minor or major from the latest `vX.Y.Z`
tag, an image for amd64 and arm64 as `X.Y.Z`, `X.Y`, from 1.0.0 also `X`, and
`latest`, and a GitHub Release. Below 1.0.0, patch is for everything that
operators need not act on, features included, and minor only for a release
that operators must act on. Label such a pull request `breaking`. Apps
that refer to `ghcr.io/meldgrove/updater:0.3` get patch releases with
their next deploy.

## License

Licensed under the [GNU Affero General Public License, version 3 only](LICENSE)
(`AGPL-3.0-only`).
