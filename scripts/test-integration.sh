#!/usr/bin/env bash
# Runs the live-Postgres integration tests (`-tags integration`) against
# throwaway Docker containers, then removes them. Four stages:
#
#   pg       PKGS (default ./internal/pg/...) against one Postgres per major in
#            PG_MAJORS, reached over a bind-mounted unix socket.
#   migrate  ./internal/migrate live tests: a PG16 source and a PG17 target over
#            TCP with a password (plus a dedicated PG15 server for the globals
#            escalation test); the test binary runs inside the postgres:17
#            image so the client tools are at least as new as the newest server.
#            They all share one container network, so that no test can reach a
#            Postgres of this machine.
#            One test runs on a server of its own, whose data directory is a
#            small tmpfs: an import has to stop before that disk is full.
#   imports  ./internal/server live tests of whole imports through the panel: stopped
#            at every single command, repeated, undone. Same images as migrate, and the
#            longest stage: RUN='TestKilledImportIntegration/^replace$' takes one kind.
#   backup   ./internal/backup deep restore-test (real initdb/pg_ctl/pgBackRest)
#            inside BACKUP_IMAGE (default: the e2e preinstalled image, which has
#            PG17 + pgBackRest installed), as an unprivileged user. Skipped with a
#            notice when that image is absent (`make e2e-images` builds it).
#
#   scripts/test-integration.sh                     # all stages, PG 15/16/17
#   PG_MAJORS="17" scripts/test-integration.sh      # pg stage on one version
#   STAGES="migrate imports" scripts/test-integration.sh
#   RUN=TestAdminNewApp STAGES=pg scripts/test-integration.sh
#
# Each pg-stage cluster's unix-socket directory is bind-mounted to a temp dir so
# the tests reach it exactly like the panel does (a local socket, trust auth
# inside the throwaway container only); psql "as the postgres OS user" runs
# through `docker exec -u postgres`. RUN, when set, filters every stage.
set -euo pipefail

GO=${GO:-go}
STAGES=${STAGES:-"pg migrate imports backup"}
PG_MAJORS=${PG_MAJORS:-"15 16 17"}
PG_IMAGE_TEMPLATE=${PG_IMAGE_TEMPLATE:-"postgres:%s-alpine"}
PKGS=${PKGS:-"./internal/pg/..."}
RUN=${RUN:-}
MIGRATE_SRC_IMAGE=${MIGRATE_SRC_IMAGE:-"postgres:16-alpine"}
MIGRATE_TGT_IMAGE=${MIGRATE_TGT_IMAGE:-"postgres:17-alpine"}
MIGRATE_PG15_IMAGE=${MIGRATE_PG15_IMAGE:-"postgres:15-alpine"}
MIGRATE_OLD_IMAGE=${MIGRATE_OLD_IMAGE:-"postgres:11-alpine"}
BACKUP_IMAGE=${BACKUP_IMAGE:-"indiepg-e2e-preinstalled:latest"}
BACKUP_PG_BINDIR=${BACKUP_PG_BINDIR:-"/usr/lib/postgresql/17/bin"}

containers=()
workdir=""
image=""
cleanup() {
	local c
	for c in "${containers[@]}"; do
		# A clean stop lets postgres remove its socket + lock files (owned by the
		# container's postgres uid, which the host user cannot delete).
		docker stop -t 10 "$c" >/dev/null 2>&1 || docker rm -f "$c" >/dev/null 2>&1 || true
	done
	if [[ -n "$workdir" ]]; then
		rm -rf "$workdir" 2>/dev/null || {
			docker run --rm --entrypoint sh -v "$workdir:/d" "${image:-alpine}" -c 'rm -rf /d/sock/.s.PGSQL.* /d/data/*' >/dev/null 2>&1 || true
			rm -rf "$workdir" || true
		}
	fi
	containers=() workdir=""
}
trap cleanup EXIT INT TERM

has_stage() { [[ " $STAGES " == *" $1 "* ]]; }

# await_ready waits for the real server (the entrypoint's init-time server also
# opens the socket, then shuts down).
await_ready() {
	local c=$1
	for _ in $(seq 1 180); do
		# (grep without -q: under pipefail an early exit would SIGPIPE docker logs.)
		if docker logs "$c" 2>&1 | grep "PostgreSQL init process complete" >/dev/null &&
			docker exec -u postgres "$c" pg_isready -q 2>/dev/null; then
			return 0
		fi
		sleep 1
	done
	docker logs "$c" || true
	echo "PostgreSQL in $c did not become ready" >&2
	exit 1
}

stage_pg() {
	local major sockdir container
	for major in $PG_MAJORS; do
		# shellcheck disable=SC2059
		image=$(printf "$PG_IMAGE_TEMPLATE" "$major")
		# The container chowns the socket dir to its postgres uid, so it lives
		# inside a dir we own (not straight in a sticky /tmp) to stay removable.
		workdir=$(mktemp -d "${TMPDIR:-/tmp}/indiepg-it.XXXXXX")
		sockdir="$workdir/sock"
		mkdir -m 0777 "$sockdir"
		container="indiepg-it-pg${major}-$$"
		containers+=("$container")
		echo "==> [pg] PostgreSQL $major ($image)"
		# Durability is pointless for a throwaway cluster and fsync dominates its
		# start-up on a busy disk, so it is off.
		docker run -d --rm --name "$container" \
			-v "$sockdir:/var/run/postgresql" \
			-e POSTGRES_HOST_AUTH_METHOD=trust \
			-e POSTGRES_INITDB_ARGS=--no-sync \
			"$image" -c fsync=off -c synchronous_commit=off -c full_page_writes=off >/dev/null
		await_ready "$container"

		INDIEPG_TEST_SOCKET="$sockdir" \
			INDIEPG_TEST_CONTAINER="$container" \
			INDIEPG_TEST_SUPERUSER_DSN="host=$sockdir user=postgres dbname=postgres sslmode=disable" \
			"$GO" test -tags integration $PKGS -count=1 -p 1 ${RUN:+-run "$RUN"}

		cleanup
	done
}

stage_migrate() {
	local pw=itpw src tgt esc old small server port
	image=$MIGRATE_TGT_IMAGE
	workdir=$(mktemp -d "${TMPDIR:-/tmp}/indiepg-it.XXXXXX")
	echo "==> [migrate] source $MIGRATE_SRC_IMAGE -> target $MIGRATE_TGT_IMAGE"
	CGO_ENABLED=0 "$GO" test -c -tags integration -o "$workdir/migrate.test" ./internal/migrate
	src="indiepg-it-migsrc-$$" tgt="indiepg-it-migtgt-$$" esc="indiepg-it-migpg15-$$" old="indiepg-it-migold-$$" small="indiepg-it-migsmall-$$"
	# esc is a dedicated PostgreSQL 15 server for the globals-escalation test,
	# which rewrites that server's roles; old is a source without generated columns.
	# The tests reach every server at 127.0.0.1, which is the target's own network: the
	# other servers and the tests join it. In the host's network the same address could
	# be somebody else's Postgres. The image would trust 127.0.0.1 without a password.
	port=5432
	for server in "$tgt $MIGRATE_TGT_IMAGE" "$src $MIGRATE_SRC_IMAGE" "$esc $MIGRATE_PG15_IMAGE" "$old $MIGRATE_OLD_IMAGE"; do
		containers+=("${server%% *}")
		docker run -d --rm --name "${server%% *}" --network "$([[ $port == 5432 ]] && echo bridge || echo "container:$tgt")" \
			-e PGPORT="$port" -e POSTGRES_PASSWORD="$pw" -e POSTGRES_INITDB_ARGS="--no-sync --auth-host=scram-sha-256" \
			"${server#* }" -c fsync=off -c synchronous_commit=off -c full_page_writes=off >/dev/null
		port=$((port + 1))
	done
	await_ready "$tgt"
	await_ready "$src"
	await_ready "$esc"
	await_ready "$old"

	docker run --rm --network "container:$tgt" -v "$workdir/migrate.test:/migrate.test:ro" \
		-v "$PWD/scripts/migrate-push.sh:/migrate-push.sh:ro" -e INDIEPG_TEST_PUSH_SCRIPT=/migrate-push.sh \
		-e INDIEPG_TEST_MIGRATE_TGT_PORT=5432 -e INDIEPG_TEST_MIGRATE_SRC_PORT=5433 \
		-e INDIEPG_TEST_MIGRATE_PG15_PORT=5434 -e INDIEPG_TEST_MIGRATE_OLD_PORT=5435 \
		-e INDIEPG_TEST_MIGRATE_PASSWORD="$pw" \
		"$MIGRATE_TGT_IMAGE" /migrate.test -test.count=1 -test.v -test.run "${RUN:-Integration}"

	# The test measures the disk of the server, so it runs inside that container.
	containers+=("$small")
	docker run -d --rm --name "$small" --tmpfs /var/lib/postgresql/data:rw,size=1200m \
		-v "$workdir/migrate.test:/migrate.test:ro" -v "$PWD/scripts/migrate-push.sh:/migrate-push.sh:ro" \
		-e POSTGRES_PASSWORD="$pw" "$MIGRATE_TGT_IMAGE" >/dev/null
	await_ready "$small"
	docker exec -u postgres -e INDIEPG_TEST_PUSH_SCRIPT=/migrate-push.sh -e INDIEPG_TEST_SMALL_DISK_PASSWORD="$pw" \
		"$small" /migrate.test -test.count=1 -test.v -test.run "${RUN:-TestImportStopsBeforeTheDiskIsFullIntegration}"
	cleanup
}

stage_imports() {
	local pw=itpw src tgt
	image=$MIGRATE_TGT_IMAGE
	workdir=$(mktemp -d "${TMPDIR:-/tmp}/indiepg-it.XXXXXX")
	mkdir "$workdir/sock" && chmod 777 "$workdir/sock"
	echo "==> [imports] source $MIGRATE_SRC_IMAGE -> target $MIGRATE_TGT_IMAGE"
	CGO_ENABLED=0 "$GO" test -c -tags integration -o "$workdir/server.test" ./internal/server
	src="indiepg-it-impsrc-$$" tgt="indiepg-it-imptgt-$$"
	containers+=("$src" "$tgt")
	docker run -d --rm --name "$src" --tmpfs /var/lib/postgresql/data:rw,size=600m -e POSTGRES_PASSWORD="$pw" "$MIGRATE_SRC_IMAGE" >/dev/null
	docker run -d --rm --name "$tgt" --tmpfs /var/lib/postgresql/data:rw,size=600m -e POSTGRES_PASSWORD="$pw" \
		-e POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256 -v "$workdir/sock:/var/run/postgresql" "$MIGRATE_TGT_IMAGE" >/dev/null
	await_ready "$src"
	await_ready "$tgt"

	# The panel reaches its own server over the socket and at 127.0.0.1:5432, so the tests
	# run in the target's network, never in the host's. They empty both servers.
	docker run --rm --network "container:$tgt" --user postgres --tmpfs /tmp:rw,exec \
		-v "$workdir/sock:/var/run/postgresql" -v "$workdir/server.test:/server.test:ro" \
		-e INDIEPG_TEST_MIGRATE_SRC_HOST="$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$src")" \
		-e INDIEPG_TEST_MIGRATE_SRC_PORT=5432 -e INDIEPG_TEST_MIGRATE_PASSWORD="$pw" \
		"$MIGRATE_TGT_IMAGE" /server.test -test.count=1 -test.v -test.run "${RUN:-Integration}"
	cleanup
}

stage_backup() {
	if ! docker image inspect "$BACKUP_IMAGE" >/dev/null 2>&1; then
		echo "==> [backup] SKIPPED: $BACKUP_IMAGE not found (run \`make e2e-images\` to build it)"
		return 0
	fi
	image=$BACKUP_IMAGE
	workdir=$(mktemp -d "${TMPDIR:-/tmp}/indiepg-it.XXXXXX")
	echo "==> [backup] deep restore-test in $BACKUP_IMAGE ($BACKUP_PG_BINDIR)"
	CGO_ENABLED=0 "$GO" test -c -tags integration -o "$workdir/backup.test" ./internal/backup
	# initdb/postgres refuse root, and the test creates a superuser role named
	# after the current OS user (so it must not be "postgres"): run it as a fresh
	# unprivileged user. No systemd boot: only the installed binaries are used.
	# Its files are in TMPDIR, not in Docker's own storage: pgBackRest syncs each of about
	# 2,000 of them, so point TMPDIR at a fast disk (on a busy hard disk the syncs alone
	# can use up the test's 15 minutes).
	mkdir -m 1777 "$workdir/data"
	docker run --rm --entrypoint sh -v "$workdir/data:/tmp" -v "$workdir/backup.test:/backup.test:ro" \
		-e INDIEPG_PG_BINDIR="$BACKUP_PG_BINDIR" -e RUN_FILTER="${RUN:-TestRestoreTestDeep_Integration}" \
		"$BACKUP_IMAGE" -c 'useradd -m itest &&
			exec runuser -u itest -- env HOME=/home/itest USER=itest INDIEPG_PG_BINDIR="$INDIEPG_PG_BINDIR" \
				/backup.test -test.count=1 -test.v -test.run "$RUN_FILTER"'
	cleanup
}

for stage in $STAGES; do
	case "$stage" in
	pg) stage_pg ;;
	migrate) stage_migrate ;;
	imports) stage_imports ;;
	backup) stage_backup ;;
	*)
		echo "unknown stage $stage (want: pg migrate imports backup)" >&2
		exit 2
		;;
	esac
done
echo "==> integration stages passed: $STAGES (pg on PostgreSQL: $PG_MAJORS)"
