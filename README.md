# indiepg

A single self-hosted binary that installs and **owns** a native PostgreSQL,
serves a private web admin panel to safely browse/query it and run backups, and
pushes Postgres + backup + host metrics to any OTLP collector.

Built for indie hackers running their own database server. It is lightweight,
fast, and **very safe** — it asks for confirmation on anything risky and enforces
read-only access at the database level, not just in the UI.

## What it does

- **Provisions** native Postgres (apt + systemd), reached over the unix socket.
- **Browse & query** read-first: a dedicated read-only role enforces read-only at
  the DB level; auto-LIMIT and statement timeouts protect the query box.
- **Roles & databases** managed via guided, confirmed actions — including
  read-only users done correctly (`ALTER DEFAULT PRIVILEGES`), explicitly-owned
  schemas, and read/write/create-object grants.
- **Command line** for the same databases and logins: `indiepg db` creates,
  shows and changes them from a root shell or a script, with dry runs and JSON.
- **Network access** stays local-only by default, with confirmed private/public
  PostgreSQL modes, SCRAM-only managed HBA rules, backup-before-change, and
  automatic rollback if PostgreSQL cannot restart.
- **PgBouncer** is opt-in and editable while running: explicit role/database
  allowlists reload live, while listener changes clearly require a restart.
- **Backups** via pgBackRest to any S3-compatible target, with rich stats,
  restore, and restore-testing.
- **Migration** across hosts (single-DB, whole-cluster, SSH-less session wizard,
  and a drop-off link for a source the panel can't reach: it `curl … | sh`-pushes
  one database to a presigned S3 URL, then the panel imports + verifies it).
  Imports run without superuser rights.
- **Observability** in an in-panel dashboard and exported via OTLP.
- **Alerting** through Pushover and generic webhooks with smart defaults.

Every shared external resource (the S3 backup repo) is claimed with a
single-writer ownership marker and **fails fast** on a foreign owner, so two
panels can never silently corrupt one repository.

## Quick start

One command on a fresh Debian/Ubuntu box. It downloads indiepg, provisions
Postgres, installs a systemd service, and prints your panel URL and a one-time
admin password:

```sh
curl -fsSL https://raw.githubusercontent.com/venkatesh-sekar/indiepg/main/scripts/install.sh | sudo sh
```

Already have the binary on the box? Skip the download — `install` does the rest,
including writing and starting the service:

```sh
sudo indiepg install
```

Either way it ends with everything you need:

```
============================================================
  indiepg is installed.
  Running now as a systemd service (auto-starts on boot).

  Panel URL       http://127.0.0.1:8443
  Admin password  <48-char password>   (shown once — save it now)
  Reset it later  sudo indiepg reset-password

  The panel binds a PRIVATE address — reach it over localhost,
  Tailscale, or your private network.
============================================================
```

No second `systemctl` step, no hand-written unit file, no guessing the URL.
The panel never binds `0.0.0.0` unless you explicitly force it.

**Lost the password?** From an SSH session on the box, generate a fresh one —
no flags, nothing to remember:

```sh
sudo indiepg reset-password                       # prints a new password, once
sudo indiepg reset-password --password 'my-pick'  # or set your own
```

**Updating.** Swap in the latest release binary and restart the service in one
step. It's a binary-only upgrade — your admin password, config, and databases
are left exactly as they are. If the panel does not answer on the new version, the
previous one is put back:

```sh
sudo indiepg update                  # latest release
sudo indiepg update --version v1.2.3 # pin a specific tag
```

**Start / stop / restart.** Thin wrappers over the systemd unit, so you don't
have to remember the service name:

```sh
sudo indiepg stop                    # stop now
sudo indiepg start                   # start again
sudo indiepg restart                 # restart
sudo systemctl disable indiepg       # stop auto-start on boot (systemd directly)
```

**Databases from the command line.** Create and manage databases and their
logins from a root shell or a script. The commands work on the same databases as
the panel, take turns with it, and show up in its audit log:

```sh
sudo indiepg db create myapp --pool        # owner, app login, read-only login; also through PgBouncer
sudo indiepg db list
sudo indiepg db show myapp                 # logins, pooler, extensions, read access, last backup
sudo indiepg db update myapp --add-extension pgcrypto --connection-limit 50
sudo indiepg db add-readonly myapp --login myapp_reports
sudo indiepg db update myapp --adopt-login old_reader --confirm myapp  # let a login that exists already read myapp
sudo indiepg db rotate-password myapp_app --confirm myapp_app
```

New passwords are saved in a file only root can read (`/root/indiepg-…json`) and
never printed. If a command is interrupted, run it again: it finishes with that file.
Such a file counts only for the logins it was made for. A database made later with
the same name gets new passwords, and `rotate-password --resume` finishes only a
rotation of the very same login. To choose the passwords yourself, pass them on
standard input:

```sh
printf '{"app":"%s","readonly":"%s"}' "$APP" "$RO" |
  sudo indiepg db create myapp --passwords-stdin --json
```

`--dry-run` shows what a command would do and changes nothing. A change that can
disturb a running app is refused until you repeat a name with `--confirm`.
`create`, `add-readonly` and `update` can be run again: they add what is missing.
With `--json`, standard output is one JSON object, and the exit code says what
happened (`indiepg db --help` lists the codes). A command waits up to 90 seconds
before it gives up: 30 for another change to finish, then 60 for an earlier run
that was interrupted. `create` waits another 35 seconds while somebody is connected
to `template1`, which PostgreSQL copies for every new database. A script's time
limit must be longer than that. To delete a database, use the panel.

> A read-only login cannot change your tables, but it can call your database's
> functions, and a `SECURITY DEFINER` function runs with its owner's rights.
> `show` and `add-readonly` name the ones it could use to write.

> After updating, restart the panel (`indiepg update` does): the commands refuse
> to change anything while an older panel is running.

**Importing a database.** An import is restored by a temporary role without
superuser rights, after a trial run in an empty scratch database. If the dump
needs more than that (PostGIS, event triggers or functions in C, for example),
the panel refuses it before it changes your databases and lists the reasons. Fix
them on the source and import again.

An import never changes a login or role that is already on the server. If a whole
server has a role with the same name, the import stops before it writes anything and
says what differs. Rename one of them, or list the roles to use as they are: they keep
their password and rights, and get what the source's role of that name owns and may
use. The notes of every import say who may use the imported data, and what differs from
the source: materialized views with other rows, settings and rights that were not copied,
extensions that belong to `postgres`, and roles that no longer own what they owned. Read
them before your app uses the database.

The notes do not name everything. Logins that were on this server before can use whatever is
open to everybody in an imported database, members of a role that was used as it is get its
rights there, and some views and functions that belong to `postgres` may stop working as
before. Check the rights after every import, and for now do not import into a server that
holds other people's databases. The changelog has the details.

The database `postgres` of a whole server is imported only under another name. If it holds
anything, the import stops first and lists the contents.

A full disk stops PostgreSQL for every database on the server. An import therefore keeps
512 MiB free on the disks with the data, the WAL and the temporary files: it does not begin
with less, and if the space runs low on the way, it is stopped and its copy removed. The
free space of tablespaces on disks of their own is not watched.

An imported database opens only once it is complete and checked. If an import stops
halfway, start it again: what it left unfinished is made anew. The Migrate page lists
what is left over, says what it is, and lets you delete it.

> The option "Trusted source" skips this protection. While the import runs, the code in
> the dump runs with full PostgreSQL rights, as a superuser: it can read, change or delete
> every database on the server, and run commands on the machine as the user `postgres`. Use
> it only for a dump that you made yourself or fully trust. Nothing can take back what such
> code did. The import itself gives no login admin rights, and event triggers arrive
> switched off. The option counts for one import, is never remembered, and shows up in the
> migration history and the audit log.

> A version upgrade is done by PostgreSQL's own `pg_upgrade`, as superuser, and
> can call functions that belong to an app. indiepg cannot prevent that. If the
> upgrade check warns about functions in table definitions, read them first.

**Uninstalling.** Remove indiepg entirely with `uninstall`:

```sh
sudo indiepg uninstall               # stop+disable+remove the service
sudo indiepg uninstall --purge       # also delete the state DB and the binary
```

> `uninstall` never touches PostgreSQL or the databases it manages — that data
> stays put. Remove Postgres yourself if you really want it gone.

> The one-liner pulls the latest [GitHub release](https://github.com/venkatesh-sekar/indiepg/releases).
> Until you've cut one, build locally (see **Dev build**) and run
> `sudo ./indiepg install`.

## Dev build

Requires Go 1.26. Node is only needed to rebuild the SPA — the built assets are
committed, so a plain `make run` works without it.

```sh
make run      # build + serve locally; prints a generated login password
make reset    # wipe local dev state for a clean slate
make test     # run the test suite
make vet      # go vet ./...

make web      # (optional) rebuild the embedded SPA after editing web/ sources
make build    # compile the static binary (CGO_ENABLED=0)
```

`make run` serves against `./indiepg-dev.db` and, on first run, prints a
generated admin password — copy it to log in. `make reset` deletes that local
state so the next run starts fresh. The frontend is compiled to static files and
embedded with `embed.FS`; the server never needs Node at runtime.

## Safety invariants

1. Read-only is enforced at the DB level via a dedicated read-only role.
2. Destructive operations require an explicit typed-name confirmation.
3. Shared external resources use single-writer ownership markers and fail fast
   on a foreign owner.
4. SQL identifiers are always quoted and escaped when building statements.
5. The panel binds private by default and audit-logs every action.
