# Changelog

## v0.21.0

**This release fixes a security problem in version upgrades, upgrade checks and
migrations. Update before you use one of these features again.**

Updating leaves your databases, logins, `pg_hba.conf` and PgBouncer settings as they are.
The one exception is WAL archiving that was set up but is off, see Known limits. Three
things to know first:

- Before you update, look in the panel whether a restore, an upgrade or an import is
  running: the updater of earlier versions does not check.
- Earlier updaters, including that of v0.20.0, can report success although the new
  version was not downloaded or does not start. Afterwards, run `indiepg version` and
  open the panel.
- Reload panel pages that were open during the update.

### Security

- **Upgrades, upgrade checks and row counts.** Whoever owns a database, or can create
  objects in one, could prepare it so that their own code ran with full admin
  (superuser) rights when an admin checked or upgraded the Postgres version, or when a
  migration counted the rows of that database, on the source or on the target.
  Superuser rights mean every database on the server and commands on the machine. The
  panel's own queries no longer run such code, and the drop-off script counts rows on
  the source in the same safe way.
- **Imports.** A dump was restored with superuser rights, so everything in it could run
  with them. Imports are now restored without these rights, see below.
- You are affected if you used one of these features with a database whose owner, or
  whose app, you do not fully trust. The panel cannot tell whether anybody made use of
  it. If in doubt, look for superusers and scheduled jobs that you did not create.
- **Known limit.** The upgrade itself is done by PostgreSQL's own `pg_upgrade`, which
  rebuilds every table as superuser, and that can call functions that belong to an app.
  indiepg cannot prevent this. The upgrade check now warns about it and names the
  databases: read those functions before you upgrade.

### Importing works differently

This applies to every kind of import: one database, a whole server, a session and a
drop-off link.

**Check the rights after every import.** Imports have known gaps that this version does not
close, and the notes of an import do not name all of them, even where they say that no login can
do more than on the source:

- Logins that were on this server before can use whatever is open to everybody (`PUBLIC`) in an
  imported database. Those with `pg_read_all_data` can read everything in it.
- If you let an import use roles that are already here, the members they have here get the rights
  of these roles in the imported databases.
- Some views, and some functions that belong to `postgres`, may stop working as before: a function
  that runs with the rights of its owner can lose access to a table, and a view can become
  read-only or show no rows.

So look after every import at who can connect to the database and what they may do in it, and try
the views and functions your app needs. For now, do not import into a server that holds other
people's databases.

**No superuser rights.** An import is first tried in an empty scratch database. What
needs superuser rights stops it before your databases are changed, and the panel lists
the reasons:

- Extensions other than btree_gin, btree_gist, citext, cube, dict_int, earthdistance,
  fuzzystrmatch, hstore, intarray, isn, lo, ltree, pg_stat_statements, pg_trgm,
  pgcrypto, plpgsql, seg, tablefunc, tcn, tsm_system_rows, tsm_system_time, unaccent,
  uuid-ossp and vector. PostGIS, pg_cron, dblink and postgres_fdw, for example, are
  refused.
- Event triggers, functions in untrusted languages such as C, foreign data wrappers,
  subscriptions, publications for all tables, operator classes, and database settings
  that only a superuser may set.
- For one database: a policy for a role that does not exist here.

The option "Trusted source" restores with superuser rights as before. **While such an import
runs, code in the dump runs as a PostgreSQL superuser:** it can read, change or delete every
database on this server and run commands on the machine as the user `postgres`. Use it only
for a dump that you made yourself or fully trust. The import itself gives no login admin
rights: what it imports belongs to ordinary roles, and event triggers arrive switched off and
are named in the notes. The option is off by default, has to be chosen for every import, and
is recorded in the migration history and the audit log.

**Nobody gets in before it is done.** Apps can connect to an imported database only once it is
complete and checked. The exception is a database that is filled in place: without Replace,
one that already exists and is not exactly as it was made. If such an import stops or fails,
part of the data can be in it, and the record of the import says so. Empty the database, or
choose Replace, before you try again.

**A stopped import can be tried again as it is.** An import undoes and removes only what it made
itself: it records every role and database by its internal ID. Before, the clean-up could
remove what somebody else, or a later import, had made under the same name. A copy that apps
can already use stays, also if the disk fills up, the panel's own files cannot be
written or the panel stops at that moment. While an import runs, its
copy is called `indiepg_import_` and 16 characters. The Migrate page lists what a stopped import
left, an unfinished copy or the previous database that is still set aside, says what each one
is, and deletes it there after you type its name.

**Who owns the data and who may use it.**

- After importing one database, everything in it belongs to the owner of the database.
  It is open to that owner, to the app login that indiepg made for the database, and to
  whoever the owner's default privileges name; those of other roles no longer apply.
  Functions that were closed to the public on the source stay closed. The settings,
  comment, connection limit and collation of the source database are not copied.
- After importing a whole server, whoever could use a database on the source can use it
  here. Logins that were on this server before, and members of roles that were used as they are,
  can get more than that, see "Check the rights after every import" above. What belonged to a
  superuser stays with one. Without "Trusted source" there are two exceptions:
  - Views, functions that run with the rights of their owner, and tables that run imported
    functions (in indexes, or through foreign keys) belong to the database owner, who can do
    everything with them. The notes name each. If such a view reads a table the owner
    has no access to, the import stops and names both, because the view would show fewer
    rows than before.
  - The rights `REFERENCES` and `TRIGGER` on a superuser's tables are left out and named.
- PostgreSQL and its extensions open some functions, views, types and languages to everybody. If
  the source had closed one and the import can't carry that over, the notes name it.
- The notes of an import say who may use the data and what differs from the source:
  settings and rights that were not copied, roles that no longer own what they owned,
  materialized views with other rows or that could not be compared, extensions that
  belong to `postgres`, and more. Read them before your app uses the database.

**Replacing a database** keeps its owner, logins, grants, settings, comment, connection
limit, encoding and collation. Before, only the owner stayed, every login on the server
could connect again, and the app's own login could not read the imported tables. Rights
on schemas, tables, columns, views, sequences, functions, procedures, types and languages
carry over to the imported ones with the same name, and a right that somebody took away
stays away. If this server cannot create a database with that collation, the import stops
before it writes anything.

**Importing a whole server**

- **never changes a login or role that is already here.** Before, overwrite gave it the
  password, attributes and memberships of the source. If the source has a role of the
  same name, the import stops before it writes anything and says what differs. Rename one
  of them, or list the roles to use as they are. Those keep their password and rights,
  and get what the source's role of that name owns and may use in the imported databases.
  A role with admin rights here cannot be chosen.
- **does not skip the source's database `postgres` without a word.** If it holds anything,
  the import stops first and lists the contents. Give it another name here, or exclude it.
- no longer fills a database that is already here, not even an empty one. Choose Replace,
  or drop the database first.
- leaves the roles it added and the databases it finished if it fails halfway, and says
  so. The next try with the same source uses these roles again, unless somebody changed one
  in the meantime: then it stops and names it. It stops at the databases that are finished:
  choose Replace, or leave them out.
- is refused if the source still holds temporary databases of indiepg itself
  (`indiepg_import_…`, `indiepg_replaced_…`, `indiepg_check_…`, `indiepg_deleting_…`). Wait until the import or
  deletion there is over, restart indiepg there to undo an interrupted one, or exclude them.

**Disk space.** An import used to check the free space only before it began, and by an
estimate that can be far too low: a full disk stops PostgreSQL for every database on the
server. Now the disks with the data, the WAL and the temporary files are watched while it
runs. If less than 512 MiB is left on one of them, the import is stopped, its copy is
removed, the original stays or comes back, and the message names the disk. An import does
not begin with less than that either. The drop-off script also sends the size of the
database, which makes the check at the beginning better; links from the earlier script
work as before.

**Also**

- An import logs in with a password on 127.0.0.1, as a temporary role. If `pg_hba.conf`
  was changed so that this is not possible, the import stops before any change and says
  which settings to check.
- With "Trusted source", an import fails when `pg_restore` ends with any error; before, an
  interrupted restore could count as finished. One database goes to its owner, never to a
  superuser. A whole server is refused if `postgres` is not a superuser on the source, as
  with managed Postgres.
- An import into an empty database that is exactly as it was made builds a new one and swaps
  it in. The empty one is closed, called `indiepg_import_…` and removed about half a minute
  after the import. With "Trusted source" every existing database is swapped like this, and the
  import stops if that would lose something, such as a function or a filled materialized view.
- In a database that is filled in place, the app login gets rights on what was imported, not on
  sequences and views of others that were there before.
- An import from a server with a newer minor version of PostgreSQL, such as 17.12 into 17.10, says
  that this server needs its PostgreSQL updates first. Before, it asked for superuser rights, which
  do not help.
- If row level security applies to the login a database is read with, the panel and the
  drop-off script stop before the dump, name the tables and say which kind of login can
  read every row.
- The drop-off script needs `psql` 9.6 or newer and checks that before it dumps.
- Imports into `postgres`, into template databases and into the temporary names of indiepg
  are refused.
- The source of a direct import takes a host name or an IP address, no connection string.
  The panel forgets its password once the import was started, or when the host, port or
  user is changed.

### Databases and logins

- **New commands** `indiepg db list`, `show`, `create`, `update`, `add-readonly` and
  `rotate-password` manage databases and their logins from a root shell or a script, with
  dry runs, JSON output and fixed exit codes. They work on the same databases as the panel
  and take turns with it. To delete a database, use the panel.
- **Read-only logins.** One made in the panel without a schema can read the whole database,
  including schemas and tables made later. Before, it could read only `public`; enter a
  schema to limit it to that one. Existing logins keep the access they have. indiepg gives
  more read access only to logins it knows to be made for that very database, so those of
  earlier versions have to be adopted first: `indiepg db update NAME --adopt-login LOGIN`.
  The panel and the commands warn about functions through which such a login could write,
  and about one that may do more than read.
- **Deleting a database** first shows how many connections it has and from which logins,
  and ends them only if you choose so. Only the very database you confirmed is deleted,
  not one that got its name in the meantime. A deletion that fails leaves the app its
  connections, its login and its entry in PgBouncer.
  - The logins that indiepg made for the database are deleted with it, unless you keep
    them. Logins that were only adopted for it stay. The panel names both first, with the
    reason why one stays. If a deletion stops halfway, other databases, logins and the
    pooler can still be changed, with one exception, see Known limits. The page Roles & Databases
    offers to finish it, also after the page was loaded again.
  - While it is being deleted, the database is called `indiepg_deleting_` and 16
    characters. If the panel or the server stops in between, it gets its name back about
    a minute after the panel is connected again. If another database has the name by then,
    it keeps the temporary one, and the panel's log says so. A major upgrade gives such a
    name back first, or does not begin.
  - Refused are databases whose owner indiepg does not manage, and the copies that an
    interrupted import can leave (`indiepg_import_…`, `indiepg_replaced_…`,
    `indiepg_check_…`), because such a copy may be the only one of your data. Delete those on
    the Migrate page.
- A new app database is ready only once nobody else is connected to it. While it is being
  created, PostgreSQL lets every login on the server in, and such a session could stay.
- `indiepg db update NAME --owner ROLE` leaves a schema alone that belongs to another role.
  If an open transaction uses something in the database, it stops after seconds and changes
  nothing, so that the app does not have to wait.
- `indiepg db rotate-password LOGIN --resume` is refused if the password was changed again
  after the credentials file was written. A file without `replaces` in it, from a test
  version, can only be resumed if the login has its password already.
- Creating a database waits up to 30 seconds while somebody is connected to `template1`,
  and then names the connections to close. Before, it failed at once.

### PgBouncer

- A new password for a login that PgBouncer serves works through PgBouncer at once. If
  other changes on the server take so long that the panel might not be able to show the
  new password any more, it keeps the old one and says so.
- Saving the Pooler page is refused if its databases or logins were changed elsewhere
  after it was opened. It loads the new settings without restarting PgBouncer and checks
  that they are in use; if not, the previous ones are put back.
- The page drops logins that no longer exist. A database that is closed for a while or
  deleted stays on it until you remove it.
- `indiepg db create` for a database that exists already also brings its entry in PgBouncer
  up to date, and says so if that fails (exit code 10).
- Turning the pooler on could be undone although nothing was wrong, while PgBouncer was
  still rereading its files. The panel now knows that state.

### Updates, upgrades and long jobs

- `indiepg update` restarts the panel only if the new version was downloaded and runs, and
  waits until the panel answers. If it does not, or if you stop the command, the previous
  version is put back and started, and the command fails and says why. Until then the
  previous version is kept next to it as `indiepg.previous-` and 16 characters.
- `indiepg update` is refused while a restore, a version upgrade, an import of any kind or
  a change that restarts PostgreSQL is running (it waits up to 30 seconds for a short one),
  and none of these starts while an update runs. New logins and passwords are refused then
  too: the restart could cut off the answer that shows the password.
- A restore and a version upgrade can no longer run at the same time. Creating or deleting
  a database waits for an import into it, and changes to extensions, tuning and network
  settings wait for each other and for backups and whole-server imports.
- A major upgrade repeats its checks after its backup, right before it begins. If one fails,
  or warns about something you have not seen yet, it stops and nothing has changed. A new
  check discards the result of the earlier one.
- If PostgreSQL starts after the panel, the panel connects by itself as soon as PostgreSQL
  answers.

### For API clients

- `DELETE /api/databases/{name}` requires the `oid` of the database: without it the answer is
  400, and 409 if another database has the name by now. `end_connections` and `delete_logins`
  say what goes with it; without them a database in use is not deleted and all logins stay.
  `GET /api/databases/{name}/deletion` says what to put in.
- Clients that log in with the session cookie must send the header `X-Indiepg-Csrf: 1` with
  every change. Bearer tokens are not affected.
- Requests that create a login or set a password answer 409 while `indiepg update` runs. `GET /api/roles`
  marks a login with `unfinished_deletion`: the name of the database whose deletion stopped
  before it got to that login.
- New optional fields for an import of a whole server: `use_existing_roles` and `postgres_as`.

### Fixed

- Closing the browser tab, or a deletion that took longer than two minutes, could leave a
  database behind that nobody could connect to. Such a database can be deleted in the panel
  now. Other changes to databases, logins, the pooler and settings no longer stop halfway for
  this reason either, and the audit log records a change whose request was cut off.
- A failed import into an existing database leaves its sequences, extensions and schemas as
  they were.
- Replacing a database by an import: once apps can use the imported database, it is never
  taken away again, so nothing they write is lost. If a later step fails, the import counts
  as finished, or the panel keeps both databases and says so.
- If moving the original aside fails while a database is replaced, it accepts connections
  again and nothing else is changed. If the panel cannot confirm that, it says so and repairs
  it by itself once PostgreSQL answers.
- After a restart during an import, the panel waits longer for the removal of the import's own
  copy. With a slow backup target it could give up too early, and the original database stayed
  away until the next start. A whole-server import that was interrupted by a crash is
  recognised from the moment its database exists.
- Materialized views hold after an import what their owner may see, not what the importing
  role saw, and a whole-server import no longer fails on one over a table with forced row level
  security.
- Databases with a low connection limit, databases that only allow reading by default, and
  every database name PostgreSQL allows can be imported.
- Access to a database that is read-only by default can be managed, and the list of databases
  no longer fails while one is being deleted.
- A backup that waits for another one uses the storage settings that were saved in the meantime.
- The panel's first start no longer fails with "database is locked".

### Known limits

- **Rights after an import** can differ from those on the source, and the notes do not name every
  difference. See "Check the rights after every import" above. That section also applies where the
  panel's result of an import says that no login can do more than on the source.
- `indiepg db update NAME --owner ROLE` hands over everything in the database that belongs to
  `postgres`, also what an import left with a superuser on purpose. Read the notes of the import
  before you change the owner.
- **Two changes can cut an app off from its own database**, although they are reported as done:
  - Making the app's login the owner of the database and then giving the database back to its
    former owner. The login can no longer connect.
  - Revoking a login's access to a single schema. This also takes away its right to connect to the
    database, and with it the access to all other schemas.

  In both cases, give the login access to the database again in the panel.
- After access to `public` is revoked, a login that can read the whole database can still read
  tables that are created there later, although the panel reports success.
- **After an import.** Extensions belong to `postgres`. The owner of an object counts as the one
  who gave the rights on it, unless a whole server is imported as a trusted source. Rights on
  large objects and foreign servers, and default privileges for schemas other than `public`, do
  not carry over when a database is replaced. What somebody added to `template1` on the source is
  not added to `template1` here. Before PostgreSQL 17, a trusted import of a whole server leaves
  the multirange type of a range type with `postgres`. The notes of the import name these where
  they apply.
- Materialized views cannot be compared with the source for an uploaded or drop-off dump, nor
  with an index on an expression, a partial index or extended statistics. The notes name them.
- Partitions that are foreign tables keep their rows on the other server. They are not imported
  and not counted. Only a trusted import can contain them.
- `pg_restore` can block itself on a table that is both clustered on an index and uses one as its
  replica identity. The import then fails and the original database stays.
- The free space of tablespaces on disks of their own is not watched during an import.
- What a stopped import left under an earlier version is not listed on the Migrate page, and only
  a database that was being replaced comes back by itself: that version recorded nothing else. The
  same goes for what was left before a major upgrade or a restore of this server.
- A new live session for a database is refused while the copy of a stopped one is there. Delete
  that copy on the Migrate page; the panel does not guess whether you still need it.
- If the source had closed the language `sql` to other logins, an import from a file does not say
  that it is open here. PostgreSQL does not write that into a dump; a live import names it.
- After Replace, the former owner of a view can read it, but not write through it. The former
  owner of a table with row level security may see no rows in it, although the notes say that it
  can use the table.
- An import without Replace into a database that is already here can refresh a materialized view
  that was there before, if the name of an imported one begins with its name. The rows it held are
  then replaced.
- If the panel cannot write to its own database at the end of an import with Replace, a later note
  can say that the import was stopped although it finished. No data is affected.
- Logins with an MD5 password cannot log in where `pg_hba.conf` asks for SCRAM, and the import
  does not warn. PostgreSQL cannot convert such a password: set a new one.
- If a tablespace of a whole-server import is already here, its rights stay as they are, without a
  note, because others may use it.
- The sending panel says "completed" once the dump is uploaded. Only the receiving panel knows
  whether the import worked.
- A live session relies on the files in your S3 bucket, also for the name of the database. Give only
  people you trust access to that bucket.
- Create no roles while an import runs: one with the name of an imported role would get
  `indiepg_admin` as its admin.
- If you closed a database yourself and an import that replaces it is stopped, the panel opens it
  again when it starts: it cannot tell who closed it.
- The export of a live session does not watch the free space, and the check at the beginning is left
  out if the size cannot be read. A dump is usually smaller than its database.
- Enter only a name in the field for the database. A connection string with a password in it is
  refused if it is a URL; another form is not recognised and is kept in the history.
- **After a restore of this server** to an earlier moment, PgBouncer and the panel's own records
  stay as they are now. Choose a moment outside an import: if it is in the middle of one that
  replaced a database, the restored one is unfinished and closed to apps, and the original is
  called `indiepg_replaced_…`. Nothing puts that back by itself: drop the unfinished one and give
  the original its name in `psql`. A database that was deleted and came back has no entry in
  PgBouncer until you run `indiepg db update NAME --pool on`, and a login whose password was
  changed since then needs a new one.
- **Before you go back to an earlier version**, finish or cancel every import. That version
  undoes an interrupted one without looking whether apps use the imported database already, so
  what they wrote would be lost, and one from a drop-off dump deletes its database by name. It
  does not know the copies called `indiepg_import_…` either. Delete them by hand there, also the
  empty one of an import that ended less than a minute before.
- If the panel is killed in the second in which it changes PgBouncer's files, a new password for a
  login that PgBouncer serves can be refused afterwards. Saving the Pooler page repairs that.
- If the panel is killed in the moment a deletion takes the database out of PgBouncer, changes to
  pooled databases are refused (exit code 4) until you finish the deletion on Roles & Databases or
  save the Pooler page. Apps are not affected.
- The panel shows a new password once. If the page is closed or loses its connection while the
  password is being changed, change it once more: the old one no longer works.
- If somebody stays connected to `template1`, the panel's API answers a new database with HTTP
  status 500, as before, and not with 409. The message is right: it names the connections to
  close. Creating the database again then finishes the job.
- Every login that can connect to a database can create large objects in it, a read-only login
  too. That is how PostgreSQL works. Such a login cannot change your tables or read the large
  objects of others, but it could fill the disk.
- If backups are set up but PostgreSQL does not archive its WAL, for example because an earlier
  attempt failed, the panel switches that on when it starts, also after an update. That restarts
  PostgreSQL, and apps lose their connections for a few seconds. Earlier versions do the same.
- `indiepg restart`, `indiepg stop` and `systemctl` do not check whether a restore or another long
  job is running.
