#!/usr/bin/env bash
# End-to-end test of the host setup (host-setup.sh) on a server with systemd,
# Docker and the Compose plugin, such as Debian or Ubuntu. It installs and
# removes systemd units, so it runs as root or with sudo; CI runs it on a
# GitHub runner. Usage: test/host.sh [image]   (without an image, it builds
# updater:test)
set -euo pipefail
cd "$(dirname "$0")/.."
source_dir=$PWD

image=${1:-}
if [ -z "$image" ]; then
  docker build --quiet --tag updater:test . > /dev/null
  image=updater:test
fi
registry=127.0.0.1:5557
app=localhost:5557/app
agent=localhost:5557/backup-agent
project=updater-host-test
unit=meldgrove-updater-$project
dir=$(mktemp -d)
# The second app: Stable releases, pinned in .env (protocol 2).
pinned=updater-host-pinned
pinned_unit=meldgrove-updater-$pinned
pinned_dir=$(mktemp -d)
# The database dumps of the pinned app before each installation.
backups=/var/backups/meldgrove-updater/$pinned
# While this file exists, the test holds the lock of a starting installation.
starting=$pinned_dir/starting

as_root() {
  if [ "$(id -u)" = 0 ]; then "$@"; else sudo "$@"; fi
}
compose() { docker compose --project-directory "$dir" "$@"; }
cleanup() {
  (cd "$dir" && as_root sh updater-setup.sh remove > /dev/null 2>&1) || true
  compose down --volumes --timeout 0 > /dev/null 2>&1 || true
  (cd "$pinned_dir" && as_root sh updater-setup.sh remove > /dev/null 2>&1) || true
  docker compose --project-directory "$pinned_dir" down --volumes --remove-orphans --timeout 0 > /dev/null 2>&1 || true
  rm -rf "$pinned_dir"
  as_root rm -rf "$backups"
  as_root rmdir /var/backups/meldgrove-updater 2> /dev/null || true
  docker rm --force updater-host-test-registry > /dev/null 2>&1 || true
  rm -rf "$dir"
}
trap cleanup EXIT

fail() {
  echo "FAIL: $*"
  compose logs updater 2>&1 | tail -n 20 || true
  as_root journalctl --unit "$unit.service" --no-pager 2>&1 | tail -n 20 || true
  docker compose --project-directory "$pinned_dir" logs updater 2>&1 | tail -n 30 || true
  as_root journalctl --unit "$pinned_unit.service" --no-pager 2>&1 | tail -n 40 || true
  exit 1
}
pass() { echo "ok: $*"; }
eventually() {
  local deadline=$((SECONDS + $1))
  shift
  until "$@"; do
    [ "$SECONDS" -lt "$deadline" ] || return 1
    sleep 0.5
  done
}
logged() { compose logs updater 2>&1 | grep "$1" > /dev/null; }
# revision <service>: the test revision of the image that the service's container runs.
revision() {
  docker inspect --format '{{index .Config.Labels "test.revision"}}' "$(compose ps --all --quiet "$1")" 2> /dev/null
}
revision_is() { [ "$(revision "$2")" = "$1" ]; }
# Keep the release tags of this app separate from the rollback fixtures.
basic=$app-basic
# publish <n>: publish Stable release 1.0.n.
publish() {
  printf 'FROM %s\nLABEL test.revision=%s org.opencontainers.image.version=1.0.%s\nHEALTHCHECK --interval=1s --timeout=2s --start-period=1s CMD true\nENTRYPOINT ["sleep"]\nCMD ["3600"]\n' "$image" "$1" "$1" |
    docker build --quiet --tag "$basic:1.0.$1" - > /dev/null
  docker push --quiet "$basic:1.0.$1" > /dev/null
}

docker run --detach --name updater-host-test-registry --publish "$registry:5000" \
  registry:3.1.2@sha256:82f6ff4a7f982960c8aa51617fea3aabc485df6e55cce80d22deb1de36f1bc3c > /dev/null
eventually 30 curl --silent --fail "http://$registry/v2/" > /dev/null || fail "the registry did not start"
publish 1

# An app as Meldgrove apps run it: a migration job, the app that waits for it,
# and the updater with its volume.
cat > "$dir/compose.yaml" << EOF
services:
  migrate:
    image: $basic:\${APP_TAG:?}
    command: ["0"]
    restart: "no"
  app:
    image: $basic:\${APP_TAG:?}
    restart: unless-stopped
    depends_on:
      migrate:
        condition: service_completed_successfully
  updater:
    image: $image
    restart: unless-stopped
    network_mode: host
    environment:
      IMAGE: $basic:\${APP_TAG:?}
      VERSION_VARIABLE: APP_TAG
      DEPLOY_HOOK_URL: \${UPDATE_DEPLOY_HOOK_URL:-}
      CHECK_INTERVAL: 1
      LISTEN: 127.0.0.1:18091
    volumes:
      - updater:/trigger
volumes:
  updater:
EOF
printf 'COMPOSE_PROJECT_NAME=%s\nAPP_TAG=1.0.1\n' "$project" > "$dir/.env"
cd "$dir"
compose up --detach --quiet-pull 2> /dev/null
eventually 15 logged "no host watches /trigger" || fail "the updater did not say that it is off"
pass "off without a deploy link or a host that watches"

docker compose run --rm -T updater host-setup > updater-setup.sh
head -n 1 updater-setup.sh | grep -q '^#!/bin/sh' || fail "host-setup printed no script"
pass "host-setup prints the setup script"

if [ "$(id -u)" != 0 ] && sh updater-setup.sh > /dev/null 2>&1; then
  fail "the setup ran without root"
fi
(cd / && ! as_root sh "$dir/updater-setup.sh" > /dev/null 2>&1) || fail "the setup ran outside the app's folder"
pass "the setup needs root and the app's folder"

as_root sh updater-setup.sh > setup.log || fail "the setup failed: $(cat setup.log)"
grep -q "Automatic updates of $project are on" setup.log || fail "the setup did not confirm: $(cat setup.log)"
systemctl is-active --quiet "$unit.path" || fail "$unit.path is not active"
eventually 15 logged "The host deploys: it watches /trigger" || fail "the updater did not switch to the host"
eventually 15 logged "The host writes the selected version to APP_TAG" || fail "the host did not enable version pinning"
pass "the setup installs the systemd units, and the updater hands deployments to the host"

publish 2
eventually 60 revision_is 2 app || fail "the host did not install the new image"
revision_is 2 migrate || fail "the migration job did not run with the new image"
[ "$(docker inspect --format '{{.State.ExitCode}}' "$(compose ps --all --quiet migrate)")" = 0 ] || fail "the migration job failed"
grep -qx "APP_TAG=1.0.2" .env || fail "the host did not pin the release"
eventually 15 systemctl is-active --quiet "$unit.path" || fail "$unit.path is not active after the deployment"
# grep without -q reads all input: with pipefail, -q can fail journalctl on SIGPIPE.
journal_has() { as_root journalctl --unit "$1" --no-pager | grep "$2" > /dev/null; }
eventually 15 journal_has "$unit.service" "Installing $basic:1.0.2" ||
  fail "the journal does not show the installation"
pass "a pinned release installs the migration first, then the app"

publish 3
eventually 60 revision_is 3 app || fail "the host did not install a second new image"
# remove deletes the result; the updater must have read it before.
eventually 15 logged "1.0.3 is installed" || fail "the updater did not read the result of 1.0.3"
pass "the next release installs as well"

as_root sh updater-setup.sh remove > remove.log || fail "remove failed: $(cat remove.log)"
grep -q "Automatic updates of $project are off" remove.log || fail "remove did not confirm"
[ ! -e "/etc/systemd/system/$unit.path" ] || fail "remove left $unit.path"
[ ! -e /usr/local/lib/meldgrove-updater ] || fail "remove left the deploy script"
eventually 15 logged "no host watches /trigger" || fail "the updater did not switch off"
publish 4
sleep 5
revision_is 3 app || fail "installed although the setup was removed"
pass "remove switches automatic updates off"

as_root sh updater-setup.sh > /dev/null 2>&1 || fail "the second setup failed"
# It installs the waiting release at once; docker compose down would collide.
eventually 60 journal_has "$unit.service" "installed: 1.0.4" || fail "the second setup did not install 1.0.4"
compose down > /dev/null 2>&1
as_root sh updater-setup.sh remove > remove.log 2>&1 || fail "remove after docker compose down failed: $(cat remove.log)"
[ ! -e "/etc/systemd/system/$unit.path" ] || fail "remove after docker compose down left $unit.path"
pass "remove works after docker compose down"

# Protocol 2: the updater picks the version and the host pins it in .env,
# waits until the app is healthy, and goes back when it is not.
# version <v> [unhealthy] [migration exit code]: push an app release.
version() {
  # shellcheck disable=SC2016 # the entrypoint's shell expands $0, not this one
  printf 'FROM %s\nUSER 0\nLABEL test.revision=%s org.opencontainers.image.version=%s\nENV MIGRATE_EXIT=%s\nRUN %s\nENTRYPOINT ["sh", "-c", "if [ \\"$0\\" = migrate ]; then exit $MIGRATE_EXIT; fi; exec sleep 3600"]\nHEALTHCHECK --interval=1s --timeout=2s --retries=2 --start-period=1s CMD test -e /healthy\n' \
    "$image" "$1" "$1" "${3:-0}" "$([ "${2:-}" = unhealthy ] && echo true || echo 'touch /healthy')" |
    docker build --quiet --tag "$app:$1" - > /dev/null
  docker push --quiet "$app:$1" > /dev/null
}
pinned_compose() { docker compose --project-directory "$pinned_dir" "$@"; }
pinned_revision() {
  docker inspect --format '{{index .Config.Labels "test.revision"}}' "$(pinned_compose ps --all --quiet app)" 2> /dev/null
}
pinned_revision_is() { [ "$(pinned_revision)" = "$1" ]; }
agent_revision() {
  docker inspect --format '{{index .Config.Labels "test.revision"}}' "$(pinned_compose ps --all --quiet backup-agent)" 2> /dev/null
}
# publish_agent <n>: push a new backup agent image under its moving tag 0.1.
# The server keeps the image it has under that tag; only the registry moves.
# It replaces the updater image's healthcheck with one that passes (not
# HEALTHCHECK NONE, which some Compose versions refuse in up --wait).
# dump-database writes a fake dump that names the agent and the app's image;
# with DUMP=fail it fails as pg_dump does.
publish_agent() {
  # Docker's containerd image store drops an image without a tag.
  local before=""
  if docker tag "$agent:0.1" "$agent:before" 2> /dev/null; then before="$agent:before"; fi
  docker build --quiet --tag "$agent:0.1" - > /dev/null << EOF
FROM $image
LABEL test.revision=agent-$1
HEALTHCHECK --interval=1s --timeout=2s --start-period=1s CMD true
ENTRYPOINT ["sh", "-c", "if [ \"\$0\" != dump-database ]; then exec sleep 3600; fi; if [ \"\$DUMP\" = fail ]; then echo 'pg_dump failed: connection to server failed.' >&2; exit 1; fi; echo \"PGDMP fake dump by agent-$1 of \$APP_IMAGE\""]
CMD ["agent"]
EOF
  docker push --quiet "$agent:0.1" > /dev/null
  if [ -n "$before" ]; then docker tag "$before" "$agent:0.1"; fi
}
env_tag() { sed -n 's/^APP_TAG=//p' "$pinned_dir/.env"; }
env_tag_is() { [ "$(env_tag)" = "$1" ]; }
status() { pinned_compose exec -T updater updater status; }
status_has() { status 2> /dev/null | jq -e "$1" > /dev/null; }
pinned_logged() { pinned_compose logs updater 2>&1 | grep "$1" > /dev/null; }

version 1.0.0
publish_agent 1
cat > "$pinned_dir/compose.yaml" << EOF
services:
  migrate:
    image: $app:\${APP_TAG:?}
    command: ["migrate"]
    restart: "no"
  app:
    image: $app:\${APP_TAG:?}
    command: ["app"]
    restart: unless-stopped
    depends_on:
      migrate:
        condition: service_completed_successfully
  updater:
    image: $image
    restart: unless-stopped
    network_mode: host
    environment:
      IMAGE: $app:\${APP_TAG:?}
      VERSION_VARIABLE: APP_TAG
      CHECK_INTERVAL: 1
      LISTEN: 127.0.0.1:18092
    volumes:
      - updater:/trigger
  backup-agent:
    image: $agent:0.1
    restart: unless-stopped
    environment:
      APP_IMAGE: $app:\${APP_TAG:?}
      DUMP: \${TEST_DUMP:-ok}
volumes:
  updater:
EOF
# Compose also reads KEY: value lines in .env.
printf '# The app of the host test\nCOMPOSE_PROJECT_NAME=%s\nAPP_TAG: 1.0.0\nOTHER=kept\n' "$pinned" > "$pinned_dir/.env"
chmod 0640 "$pinned_dir/.env"
cd "$pinned_dir"
pinned_compose up --detach --wait --quiet-pull > up.log 2>&1 || fail "the pinned app did not start: $(tail -n 5 up.log)"
docker compose run --rm -T updater host-setup > updater-setup.sh
# Another app on the server still runs updater 0.1 with its deploy script.
as_root sh -c 'mkdir -p /usr/local/lib/meldgrove-updater && printf "#!/bin/sh\n# updater 0.1\n" > /usr/local/lib/meldgrove-updater/deploy'
as_root sh updater-setup.sh > setup.log || fail "the setup of the pinned app failed: $(cat setup.log)"
grep -qx "# updater 0.1" /usr/local/lib/meldgrove-updater/deploy || fail "the setup replaced the deploy script of updater 0.1"
as_root rm /usr/local/lib/meldgrove-updater/deploy
grep -q "writes each version it installs to APP_TAG" setup.log || fail "the setup did not name the variable: $(cat setup.log)"
eventually 20 status_has '.mode == "host" and .channelLocked == null and .channels == ["stable","unstable","main","manual"] and .manualSources and .installedSource == "stable" and .installed == "1.0.0"' || fail "unexpected status: $(status)"
pass "a host setup of protocol 2 lets the app choose versions"

[ "$(agent_revision)" = agent-1 ] || fail "the backup agent runs $(agent_revision)"
publish_agent 2
version 1.0.1
eventually 90 status_has '.last.version == "1.0.1" and .last.result == "installed"' || fail "1.0.1 did not install: $(status)"
[ "$(agent_revision)" = agent-2 ] || fail "the backup agent still runs $(agent_revision) after the update"
pass "an update pulls the backup agent's moved tag"
env_tag_is 1.0.1 || fail ".env has APP_TAG=$(env_tag)"
pinned_revision_is 1.0.1 || fail "the app runs $(pinned_revision)"
if ! grep -qx "OTHER=kept" .env || ! grep -q "^# The app of the host test" .env; then
  fail ".env lost its other lines: $(cat .env)"
fi
[ "$(stat -c %a .env)" = 640 ] || fail ".env changed its mode to $(stat -c %a .env)"
pass "a release installs: pinned in .env, migrated, started, healthy, reported"

# dump_count: the number of dumps the server keeps.
dump_count() { as_root find "$backups" -name '*.dump' | wc -l; }
first_dump=$(as_root find "$backups" -name "$pinned-1.0.0-*T*Z.dump")
[ -n "$first_dump" ] || fail "no dump of 1.0.0: $(as_root ls -la "$backups")"
[ "$(as_root cat "$first_dump")" = "PGDMP fake dump by agent-2 of $app:1.0.0" ] ||
  fail "the newly pulled agent did not dump before the version changed: $(as_root cat "$first_dump")"
[ "$(as_root stat -c '%a %U' "$backups" "$first_dump" | tr '\n' ' ')" = "700 root 600 root " ] ||
  fail "the dump is not for root only: $(as_root stat -c '%a %U %n' "$backups" "$first_dump")"
journal_has "$pinned_unit.service" "Database before the update: $first_dump" || fail "the journal does not name the dump"
pass "an installation first dumps the database with the backup agent, for root only"

# The volume belongs to the unprivileged updater: links it places there must
# never make the root deploy script write elsewhere.
canary=$(mktemp)
echo untouched > "$canary"
chmod 0600 "$canary"
pinned_compose exec -T updater sh -c "ln -sf '$canary' /trigger/progress.new && ln -sf '$canary' /trigger/result.new" ||
  fail "could not place the links"

version 1.0.2 unhealthy
eventually 120 status_has '.last.version == "1.0.2" and .last.result == "rolled-back"' || fail "1.0.2 was not rolled back: $(status)"
env_tag_is 1.0.1 || fail ".env has APP_TAG=$(env_tag) after the rollback"
eventually 30 pinned_revision_is 1.0.1 || fail "the app runs $(pinned_revision) after the rollback"
status_has '.last.message | test("unhealthy")' || fail "the rollback does not say why: $(status)"
status_has ".last.message | startswith(\"Database before the update: $backups/$pinned-1.0.1-\")" ||
  fail "the rollback does not name the dump: $(status)"
sleep 5
status_has '.installing == null and .available.failed != null' || fail "the failed version is tried again: $(status)"
pass "an unhealthy release goes back to the version before and is not tried again"
if [ "$(cat "$canary")" != untouched ] || [ "$(stat -c %a "$canary")" != 600 ]; then
  fail "the deploy script followed a link in the volume"
fi
rm -f "$canary"
pass "links in the volume do not redirect the root deploy script"

version 1.0.3 healthy 3
eventually 120 status_has '.last.version == "1.0.3" and .last.result == "rolled-back"' || fail "1.0.3 was not rolled back: $(status)"
status_has '.last.message | test("migrate")' || fail "the failed migration is not named: $(status)"
env_tag_is 1.0.1 || fail ".env has APP_TAG=$(env_tag) after the failed migration"
pass "a failed migration goes back to the version before"
if [ "$(dump_count)" != 2 ] || as_root test -e "$first_dump"; then
  fail "the two newest dumps are not the only ones: $(as_root ls "$backups")"
fi
pass "the server keeps the two newest dumps"

if pinned_compose exec -T updater updater channel preview > /dev/null 2>&1; then fail "accepted the old Preview channel"; fi
# Another installation on this server is starting its app.
touch "$starting"
# shellcheck disable=SC2016 # the inner shell expands $0, not this one
as_root flock --shared /var/lib/meldgrove-updater/.lock sh -c 'while [ -e "$0" ]; do sleep 0.2; done' "$starting" &
version 1.0.4-preview.1
version 1.0.4-rc.1
version 1.0.4-main.1
version 1.0.4
eventually 90 status_has '.last.version == "1.0.4" and .last.result == "installed"' || fail "the release did not install: $(status)"
env_tag_is 1.0.4 || fail ".env has APP_TAG=$(env_tag)"
pass "only the final release installs automatically"
sleep 2
docker image ls "$app" --format "{{.Tag}}" | grep -x 1.0.0 > /dev/null || fail "images were removed while another installation starts"
rm "$starting"
wait "$!"
pass "no installation removes images while another one starts its app, and none waits"

version 2.0.0
eventually 30 status_has '.channel == "stable" and .attention.version == "2.0.0" and .available == null' || fail "2.0.0 is not shown as needing upgrade steps: $(status)"
sleep 3
env_tag_is 1.0.4 || fail "a new series installed on its own"
# The digest fixtures below write a matching request and state. Pause
# scheduled state writes until the second request restarts this updater.
sed -i 's/CHECK_INTERVAL: 1$/CHECK_INTERVAL: 3600/' compose.yaml
pinned_compose exec -T updater updater install 2.0.0 > /dev/null || fail "the manual install was refused"
eventually 90 status_has '.last.version == "2.0.0" and .last.result == "installed"' || fail "2.0.0 did not install: $(status)"
pinned_revision_is 2.0.0 || fail "the app runs $(pinned_revision)"
pass "a new series waits for an admin, who installs it"

docker image ls "$app" --format "{{.Tag}}" | grep -x 1.0.0 > /dev/null && fail "the oldest release was not removed"
docker image ls "$app" --format "{{.Tag}}" | grep -x 1.0.4 > /dev/null || fail "the version before was removed"
eventually 15 journal_has "$pinned_unit.service" "rolled-back: 1.0.2" || fail "the journal does not show the rollback"
pass "older releases are removed, the one before is kept, the journal tells"

# The digest pin: a request that names a digest (from updater 0.2.5, for an
# app whose images are signed) installs that image only. The test's images
# carry no signatures, so the test leaves such requests itself, as the
# updater does.
registry_digest() {
  curl --silent --head --header "Accept: application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json" \
    "http://$registry/v2/app/manifests/$1" | tr -d '\r' | sed -n 's/^[Dd]ocker-[Cc]ontent-[Dd]igest: *//p'
}
# Without Docker Compose, which a broken .env stops.
updater_exec() {
  docker exec --interactive "$(docker ps --quiet --filter "label=com.docker.compose.project=$pinned" \
    --filter label=com.docker.compose.service=updater)" "$@"
}
ask() {
  updater_exec sh -c 'cat > /trigger/state.json' << EOF
{"format":2,"image":"$app:$(env_tag)","channel":"stable","install":{"id":"$1","version":"$2","digest":"$3","manual":true,"published":true,"stableOnly":true,"startedAt":"$(date -u +%Y-%m-%dT%H:%M:%SZ)"}}
EOF
  updater_exec sh -c "printf 'protocol=2\nid=%s\nversion=%s\ndigest=%s\n' '$1' '$2' '$3' > /trigger/.request && mv /trigger/.request /trigger/deploy"
}
# point <repository> <from> <tag>: move a tag on the registry only.
point() {
  local type
  type=$(curl --silent --fail --output manifest.json --write-out '%{content_type}' \
    --header "Accept: application/vnd.oci.image.index.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.v2+json" \
    "http://$registry/v2/$1/manifests/$2")
  curl --silent --fail --output /dev/null --request PUT --header "Content-Type: $type" --data-binary @manifest.json \
    "http://$registry/v2/$1/manifests/$3"
}
journal_count() { as_root journalctl --unit "$pinned_unit.service" --no-pager | grep -c "$1" || true; }
newest_dump() { as_root find "$backups" -name '*.dump' -printf '%T@ %p\n' | sort -n | tail -n 1; }
dump_before=$(newest_dump)
ask 0a1b 2.0.0 sha256:0000000000000000000000000000000000000000000000000000000000000000
eventually 90 journal_has "$pinned_unit.service" "failed: 2.0.0 (Could not download $app:2.0.0" ||
  fail "a request for a digest that the registry does not have did not fail"
env_tag_is 2.0.0 || fail ".env has APP_TAG=$(env_tag) after the refused digest"
[ "$(newest_dump)" = "$dump_before" ] || fail "the database was dumped before the image was there"
pass "a request for an image that the registry does not have fails before the dump and before .env changes"
digest=$(registry_digest 2.0.0)
# Docker Compose repeats a line of .env that it cannot read. The app shows
# the message, so it must not hold the value.
cp -p .env env.good
printf "DATABASE_URL='postgres://app:made-up-password@db/app\n" >> .env
ask 0a1d0 2.0.0 "$digest"
eventually 90 journal_has "$pinned_unit.service" "failed: 2.0.0 (The server has no checked image for the service updater: failed to read" ||
  fail "a broken .env does not fail the installation"
if updater_exec cat /trigger/result | grep made-up-password > /dev/null; then
  fail "the message for the app holds a value of .env"
fi
mv env.good .env
pass "a line of .env that Docker Compose cannot read stays out of the app's message"
installs=$(journal_count "installed: 2.0.0")
installed_again() { [ "$(journal_count "installed: 2.0.0")" -gt "$installs" ]; }
# Docker Compose must start the checked image, without pulling the tag again,
# also for services with pull_policy: always.
awk -v image="    image: $app:" 'index($0, image) == 1 { print; print "    pull_policy: always"; next } { print }' compose.yaml > compose.next
mv compose.next compose.yaml
# The tag moves after the updater checked the image, here and in the registry.
checked_image=$(docker image inspect --format '{{.Id}}' "$app:2.0.0")
point app 1.0.4 2.0.0
docker tag "$app:1.0.4" "$app:2.0.0"
# Nanoseconds: docker events counts whole seconds otherwise.
sed -i 's/CHECK_INTERVAL: 3600$/CHECK_INTERVAL: 1/' compose.yaml
since=$(date +%s.%N)
ask 0a1c 2.0.0 "$digest"
eventually 120 installed_again || fail "a request with the image's digest did not install"
journal_has "$pinned_unit.service" "$app:2.0.0 is $digest, the image whose signature the updater checked" || fail "the journal does not name the checked digest"
[ "$(newest_dump)" != "$dump_before" ] || fail "no dump before the installation with a digest"
pulls=$(docker events --since "$since" --until "$(date +%s.%N)" --filter type=image --filter event=pull --format '{{.Actor.ID}}' | grep -cx "$app:2.0.0" || true)
[ "$pulls" = 0 ] || fail "the tag $app:2.0.0 was pulled $pulls times during the installation"
pinned_revision_is 2.0.0 || fail "the app followed the moved tag: $(pinned_revision)"
[ "$(docker image inspect --format '{{.Id}}' "$app:2.0.0")" = "$checked_image" ] || fail "the moved tag replaced the image on the server"
sed -i '/^    pull_policy: always$/d' compose.yaml
point app "$digest" 2.0.0
pass "a request with a digest installs that image although its tag moved, and never pulls the tag; one without a digest installs as before (above)"

printf 'TEST_DUMP=fail\n' >> .env
version 2.0.1
eventually 90 status_has '.last.version == "2.0.1" and .last.result == "failed"' || fail "2.0.1 did not fail: $(status)"
status_has '.last.message == "The database backup before the update failed: pg_dump failed: connection to server failed. 2.0.0 keeps running. To install without it, set UPDATE_BACKUP=off in .env."' ||
  fail "the failure does not explain the dump: $(status)"
env_tag_is 2.0.0 || fail ".env has APP_TAG=$(env_tag) after the failed dump"
pinned_revision_is 2.0.0 || fail "the app runs $(pinned_revision) after the failed dump"
if [ -n "$(as_root find "$backups" -name '*.partial')" ] || [ "$(dump_count)" != 2 ]; then
  fail "the failed dump left files: $(as_root ls -a "$backups")"
fi
pass "a failed dump stops the installation before anything changed"

printf 'UPDATE_BACKUP="off" # the agent fails\n' >> .env
pinned_compose exec -T updater updater install 2.0.1 > /dev/null || fail "the manual install of 2.0.1 was refused"
eventually 90 status_has '.last.version == "2.0.1" and .last.result == "installed"' || fail "2.0.1 did not install: $(status)"
eventually 15 journal_has "$pinned_unit.service" "UPDATE_BACKUP=off: no database backup" || fail "the journal does not say why there is no dump"
pass "UPDATE_BACKUP=off installs without a dump"
# 2.0.0 was pulled by its digest: a rollback would need it under its tag.
sleep 2
[ "$(docker image inspect --format '{{.Id}}' "$app:2.0.0" 2> /dev/null)" = "$checked_image" ] || fail "the image of the version before was removed"

sed -i '/^TEST_DUMP=/d; /^UPDATE_BACKUP=/d' .env

# The images of the backup agent and the updater, by their names on GHCR:
# only what the release workflow signed for the same repository may run.
# Real releases, copied with their attestations, and an own build without.
# The compose file replaces the agent's command, since the test has no
# database; the fake dump names the image that wrote it.
signed_agent=localhost:5557/meldgrove/backup-agent
signed_updater=localhost:5557/meldgrove/updater
copy_image() { python3 -I "$source_dir/test/copy_image.py" copy "$1" "$2" "$registry/$3" > /dev/null; }
copy_image meldgrove/backup-agent 0.1.1 meldgrove/backup-agent
copy_image meldgrove/backup-agent 0.1.2 meldgrove/backup-agent
copy_image meldgrove/updater 0.3.0 meldgrove/backup-agent
copy_image meldgrove/updater 0.3.0 meldgrove/updater
copy_image meldgrove/updater 0.3.1 meldgrove/updater
for name in "$signed_agent" "$signed_updater"; do
  printf 'FROM %s\nENV APP_VERSION=unsigned\n' "$image" | docker build --quiet --tag "$name:unsigned" - > /dev/null
  docker push --quiet "$name:unsigned" > /dev/null
done
# service_version <service>: the version that the image of its container names.
service_version() {
  docker inspect --format '{{range .Config.Env}}{{println .}}{{end}}' "$(pinned_compose ps --all --quiet "$1")" 2> /dev/null |
    sed -n 's/^APP_VERSION=//p'
}
newest_dump_is() { [ "$(as_root cat "$(newest_dump | cut -d ' ' -f 2-)")" = "PGDMP fake dump by backup-agent $1" ]; }
docker pull --quiet "$signed_agent:0.1.1" > /dev/null
docker tag "$signed_agent:0.1.1" "$signed_agent:0.1"
docker tag "$image" "$signed_updater:0.3"
sed -i '/^  backup-agent:/,/^volumes:/{/^volumes:/!d}' compose.yaml
sed -i "s|^    image: $image\$|    image: $signed_updater:0.3|; /^volumes:/,\$d" compose.yaml
cat >> compose.yaml << EOF
  backup-agent:
    image: $signed_agent:0.1
    pull_policy: always
    restart: unless-stopped
    entrypoint:
      - sh
      - -c
      - 'if [ "\$\$0" != dump-database ]; then exec sleep 3600; fi; echo "PGDMP fake dump by backup-agent \$\$APP_VERSION"'
    command: ["agent"]
    healthcheck:
      test: ["CMD", "true"]
      interval: 1s
volumes:
  updater:
EOF
pinned_compose up --detach --wait --pull never > up.log 2>&1 || fail "the signed agent did not start: $(tail -n 5 up.log)"
[ "$(service_version backup-agent)" = 0.1.1 ] || fail "the agent runs $(service_version backup-agent)"
own_updater=$(service_version updater)

point meldgrove/backup-agent unsigned 0.1
point meldgrove/updater unsigned 0.3
version 2.0.2
eventually 90 status_has '.last.version == "2.0.2" and .last.result == "installed"' || fail "2.0.2 did not install: $(status)"
newest_dump_is 0.1.1 || fail "an unsigned agent wrote the dump"
[ "$(service_version backup-agent)" = 0.1.1 ] || fail "the agent runs $(service_version backup-agent), which is not signed"
[ "$(service_version updater)" = "$own_updater" ] || fail "the updater runs $(service_version updater), which is not signed"
for name in "$signed_agent:0.1" "$signed_updater:0.3"; do
  eventually 15 journal_has "$pinned_unit.service" "Did not update $name; the server keeps the image it has. not signed: $name" ||
    fail "the journal does not say why $name stays"
done
pass "an unsigned image under the tag of the backup agent or the updater is not used, and the update still installs"

point meldgrove/backup-agent 0.3.0 0.1
version 2.0.3
eventually 90 status_has '.last.version == "2.0.3" and .last.result == "installed"' || fail "2.0.3 did not install: $(status)"
newest_dump_is 0.1.1 || fail "an image signed for another repository wrote the dump"
[ "$(service_version backup-agent)" = 0.1.1 ] || fail "the agent runs $(service_version backup-agent), which is signed for another repository"
eventually 15 journal_has "$pinned_unit.service" "the server keeps the image it has. not valid: $signed_agent:0.1" ||
  fail "the journal does not say that the agent's signature is for another repository"
pass "an image signed for another repository is not used as the backup agent"

point meldgrove/backup-agent 0.1.2 0.1
point meldgrove/updater 0.3.1 0.3
version 2.0.4
eventually 90 status_has '.last.version == "2.0.4" and .last.result == "installed"' || fail "2.0.4 did not install: $(status)"
newest_dump_is 0.1.2 || fail "the new signed agent did not write the dump"
[ "$(service_version backup-agent)" = 0.1.2 ] || fail "the agent runs $(service_version backup-agent), not 0.1.2"
[ "$(service_version updater)" = 0.3.1 ] || fail "the updater runs $(service_version updater), not 0.3.1"
pass "new signed versions of the backup agent and the updater arrive with the next update"

# Signed for the same repository, but older than what the server has.
point meldgrove/backup-agent 0.1.1 0.1
point meldgrove/updater 0.3.0 0.3
version 2.0.5
eventually 90 status_has '.last.version == "2.0.5" and .last.result == "installed"' || fail "2.0.5 did not install: $(status)"
[ "$(service_version backup-agent)" = 0.1.2 ] || fail "the agent went back to $(service_version backup-agent)"
[ "$(service_version updater)" = 0.3.1 ] || fail "the updater went back to $(service_version updater)"
eventually 15 journal_has "$pinned_unit.service" "the server keeps the image it has. Its tag points to 0.1.1, which is older than 0.1.2" ||
  fail "the journal does not say that the agent's tag went back"
pass "a tag that goes back to an older signed release does not replace the image on the server"

# The compose file names a tag that the server does not have, and that points
# to an unsigned image; the running containers still have the tag before.
refused() {
  local service=$1 name=$2 tag=$3 release=$4
  dump_before=$(newest_dump)
  point "meldgrove/${name##*/}" unsigned new
  sed -i "s|^    image: $name:$tag\$|    image: $name:new|" compose.yaml
  version "$release"
  eventually 90 status_has ".last.version == \"$release\" and .last.result == \"failed\" and (.last.message | startswith(\"The server has no checked image for the service $service: not signed: $name:new\"))" ||
    fail "$release did not fail: $(status)"
  env_tag_is 2.0.5 || fail ".env has APP_TAG=$(env_tag) after the refused $service"
  [ "$(newest_dump)" = "$dump_before" ] || fail "a dump was written before the refused $service"
  sed -i "s|^    image: $name:new\$|    image: $name:$tag|" compose.yaml
}
refused backup-agent "$signed_agent" 0.1 2.0.6
refused updater "$signed_updater" 0.3 2.0.7
pass "a new tag in the compose file that points to an unsigned image stops the installation before anything changes"
# The updater under test again.
sed -i "s|^    image: $signed_updater:0.3\$|    image: $image|" compose.yaml
pinned_compose up --detach --no-deps --pull never updater > /dev/null 2>&1

sed -i '/^  backup-agent:/,/^volumes:/{/^volumes:/!d}' compose.yaml
# The final test supplies a synthetic approved job to the host. Keep
# scheduled checks from overwriting the fixture between the two writes.
sed -i 's/CHECK_INTERVAL: 1$/CHECK_INTERVAL: 3600/' compose.yaml
version 2.0.8
eventually 90 status_has '.last.version == "2.0.8" and .last.result == "installed"' || fail "2.0.8 did not install: $(status)"
eventually 15 journal_has "$pinned_unit.service" "no backup-agent service" || fail "the journal does not say that there is no agent"
pass "an app without the backup agent installs without a dump"

# These local images have no attestations. As in the digest tests above,
# seed the state and host request a successful verification would produce.
# Reassign each tag before the host pulls. Even with pull_policy: always
# Compose must keep the exact image approved by the operator.
ask_manual() {
  local id=$1 build=$2 source=$3 approved=$4
  docker tag "$app:2.0.8" "$app:$build"
  docker push --quiet "$app:$build" > /dev/null
  pinned_compose exec -T updater sh -c 'cat > /trigger/state.json' << EOF
{"format":2,"image":"$app:$(env_tag)","channel":"stable","install":{"id":"$id","version":"$build","digest":"$approved","manual":true,"published":true,"stableOnly":true,"startedAt":"$(date -u +%Y-%m-%dT%H:%M:%SZ)"}}
EOF
  printf 'protocol=2\nid=%s\nversion=%s\ndigest=%s\nmanual=%s\n' "$id" "$build" "$approved" "$source" |
    pinned_compose exec -T updater sh -c 'cat >/trigger/.request && mv /trigger/.request /trigger/deploy'
}
awk -v image="    image: $app:" 'index($0, image) == 1 { print; print "    pull_policy: always"; next } { print }' compose.yaml > compose.next
mv compose.next compose.yaml
version 2.0.9-main.1
main_digest=$(registry_digest 2.0.9-main.1)
ask_manual 0a1d 2.0.9-main.1 main "$main_digest"
eventually 90 status_has '.last.result == "installed" and .installedSource == "main" and .automaticBlocked != null' || fail "main did not install: $(status)"
env_tag_is "2.0.9-main.1@$main_digest" || fail "the server lost the digest: $(env_tag)"
pinned_revision_is 2.0.9-main.1 || fail "the app followed a moved tag: $(pinned_revision)"
version 2.0.9-rc.1 unhealthy
candidate_digest=$(registry_digest 2.0.9-rc.1)
ask_manual 0a1e 2.0.9-rc.1 unstable "$candidate_digest"
eventually 120 status_has '.last.version == "2.0.9-rc.1" and .last.result == "rolled-back"' || fail "the unhealthy candidate did not roll back: $(status)"
env_tag_is "2.0.9-main.1@$main_digest" || fail "rollback lost the approved digest: $(env_tag)"
pinned_revision_is 2.0.9-main.1 || fail "rollback started $(pinned_revision)"
pass "a moved tag cannot replace an approved main build or release candidate, even on rollback"

# Images pulled by digest have no tag.
has_image() { docker image ls --all --digests "$app" --format '{{.Tag}} {{.Digest}}' | grep -Fx "<none> $1" > /dev/null; }
has_image "$candidate_digest" || fail "the image of the failed candidate is not on the server"
version 2.0.9-main.2
next_digest=$(registry_digest 2.0.9-main.2)
ask_manual 0a1f 2.0.9-main.2 main "$next_digest"
eventually 90 status_has '.last.version == "2.0.9-main.2" and .last.result == "installed"' || fail "the next main build did not install: $(status)"
candidate_gone() { ! has_image "$candidate_digest"; }
eventually 15 candidate_gone || fail "an older image without a tag was not removed"
has_image "$next_digest" || fail "the image of the running build was removed"
has_image "$main_digest" || fail "the image of the build before was removed"
pass "older development builds are removed, the one before is kept"

as_root sh updater-setup.sh remove > remove.log || fail "remove failed: $(cat remove.log)"
grep -q "The database dumps before updates stay in $backups" remove.log || fail "remove does not name the dumps: $(cat remove.log)"
eventually 20 status_has '.mode == "off"' || fail "the updater did not switch off: $(status)"
pass "remove switches the pinned app off"

echo "All host tests passed."
