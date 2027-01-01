#!/usr/bin/env bash
# Runs TestPoolerIntegration in a throwaway container with a real Postgres 17 and
# a real PgBouncer, once per version. The container is removed afterwards.
#
#   PGBOUNCER_VERSIONS="1.25.2 1.26.2" internal/dbadmin/testdata/pooler-integration.sh
set -euo pipefail
cd "$(dirname "$0")/../../.."
: "${PGBOUNCER_VERSIONS:=1.25.2 1.26.2}" "${GO:=go}"
name=indiepg-it-pooler-$$
work=$(mktemp -d)
trap 'docker rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

CGO_ENABLED=0 "$GO" test -c -tags integration -o "$work/dbadmin.test" ./internal/dbadmin

# There is no systemd in the container; this does what the unit does.
cat >"$work/systemctl" <<'SHIM'
#!/bin/sh
echo "$*" >>/var/log/systemctl.log
start() { pgrep -x pgbouncer >/dev/null || sudo -u postgres pgbouncer -q -d /etc/pgbouncer/pgbouncer.ini; }
case "$1" in
start | enable) start ;;
restart) pkill -x pgbouncer; while pgrep -x pgbouncer >/dev/null; do sleep 0.1; done; start ;;
reload) pkill -HUP -x pgbouncer ;;
is-active) pgrep -x pgbouncer >/dev/null && echo active || { echo inactive; exit 3; } ;;
esac
SHIM
chmod +x "$work/systemctl"

for version in $PGBOUNCER_VERSIONS; do
	docker rm -f "$name" >/dev/null 2>&1 || true
	# Nothing here has to survive, so nothing waits for the disk.
	docker run -d --init --name "$name" --tmpfs /var/lib/postgresql/data --tmpfs /etc/pgbouncer:mode=0755 --tmpfs /tmp:exec \
		-e POSTGRES_PASSWORD=throwaway \
		postgres:17-bookworm -c max_connections=200 -c fsync=off >/dev/null
	docker cp -q "$work/systemctl" "$name:/usr/local/bin/systemctl"
	docker cp -q "$work/dbadmin.test" "$name:/dbadmin.test"
	docker exec "$name" bash -euc '
		export DEBIAN_FRONTEND=noninteractive
		install() { apt-get -qq install -y "$@" >/tmp/apt.log 2>&1 || { cat /tmp/apt.log; exit 1; }; }
		printf "#!/bin/sh\nexit 101\n" >/usr/sbin/policy-rc.d; chmod +x /usr/sbin/policy-rc.d
		echo force-unsafe-io >/etc/dpkg/dpkg.cfg.d/no-sync
		apt-get -qq update; install ca-certificates procps sudo
		apt=/etc/apt/sources.list.d
		key=$(grep -ohE "signed-by=[^] ]+" $apt/* | head -1)
		echo "deb [$key] https://apt-archive.postgresql.org/pub/repos/apt bookworm-pgdg-archive main" >$apt/archive.list
		apt-get -qq update
		install "pgbouncer='"$version"'-*"
		mkdir -p /var/log/postgresql /run/postgresql; chown postgres /var/log/postgresql /run/postgresql
		until sudo -u postgres psql -qc "SELECT 1" -h 127.0.0.1 >/dev/null 2>&1; do sleep 0.5; done
		# The image trusts local connections, which would hide a wrong password.
		sed -i "s/^\(host.*\)trust$/\1scram-sha-256/" "$PGDATA/pg_hba.conf"
		sudo -u postgres psql -q -c "SELECT pg_reload_conf()" -c "CREATE ROLE indiepg_admin LOGIN CREATEROLE CREATEDB" \
			-c "CREATE ROLE indiepg_readonly LOGIN IN ROLE pg_read_all_data" >/dev/null
	'
	docker exec -e INDIEPG_POOLER_CONTAINER=1 "$name" /dbadmin.test -test.v -test.run TestPoolerIntegration
done
