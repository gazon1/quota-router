# Backup and restore of the managed deployment (issue #229)

The managed deployment has two persistent stores with one writer each:

| Store | Owner | Holds |
|---|---|---|
| `controller-db` volume | the controller | the routing decisions, the single-use consumptions, the budget admissions, the quota observations and the usage accounting |
| `bifrost-data` volume | the gateway | the pending usage events, the reservations, the dead letters, the quarantine and the status markers |

A backup of one of them restores an installation whose accounting and whose
undelivered gateway events no longer describe the same history. This is the
procedure that takes both, checks them together and restores them together.

The database alone is still backed up and restored on its own — see
[storage.md](./storage.md#backup-and-restore). This page is the procedure for
the whole deployment.

## The consistency boundary

The writers are stopped for the duration of the backup:

```sh
cd deploy
docker compose -f compose.yaml -f compose.bifrost.override.yaml stop quota-controller bifrost
```

Nothing is written while the backup is taken, so the two halves of the
archive describe the same moment. There is no online snapshot and no claim of
one: the boundary is the simplest one there is, and it costs the traffic of
the deployment for the length of the backup.

**The recovery point is the moment the writers were stopped.** Everything the
deployment accepted before that moment is in the archive; everything after it
is not. The recovery point objective of the deployment is therefore the time
between two backups, and nothing in the procedure recovers a request that was
accepted after the backup was taken. The controller re-learns the quota state
by polling, so a restored deployment starts with a stale quota and refreshes
it; the usage events of the attempts that were made in between are not
recoverable and are not claimed to be.

## The backup

```sh
cd deploy
sh ./backup-deployment.sh              # into ./backups, then verified
sh ./backup-deployment.sh /srv/backups  # somewhere else
```

The script:

1. stops the writers,
2. snapshots the database with the controller's own mechanism (`VACUUM INTO`,
   the same one the single-database backup uses), so the copy holds every
   committed page and needs no `-wal`/`-shm` sidecar,
3. copies the spool of the gateway as it is on the disk — every file of the
   directory, so a reservation and a dead letter are never discarded by a
   backup,
4. writes both into one archive with one manifest,
5. verifies the archive, and only then publishes it under its own name.

The name of the archive carries the moment and the process id, so two runs
never collide. The publication is a hard link, which fails when the name is
taken: an archive is never replaced, because a recovery point that can be
replaced by accident is not a recovery point.

The gateway's own tools do the work of the gateway's side: `outbox-admin
list` produces the listing of the records the manifest counts, so the counts
are the counts of the gateway and not a guess of a file name. A deployment
without the gateway has no spool, and the manifest counts nothing.

The listing is required, not optional. A gateway that cannot read its own
spool cannot say what the spool holds, and an archive whose counts are a
guess is not a recovery point: the backup stops there, publishes nothing and
leaves the deployment as it was. The same is true of the consistency boundary:
if a writer is still running after the writers were stopped, the backup stops
there as well, because the two halves of the archive would describe different
moments.

The listing and the copied spool are compared with each other, and they are
one description of the same spool. A record the listing names and the copy
does not hold would be lost by the backup, and a record the copy holds and the
listing does not name cannot be counted by the manifest. Either of them stops
the backup. The files of the spool that are not records — the markers of the
state and the state file itself — are kept in the archive and are not counted
as records: they are evidence of the state of the gateway, and the backup
never throws a file of the spool away.

The archive holds the files of the spool themselves, and never the content of
a file that is somewhere else. A symbolic link in the spool is therefore not
followed: the backup stops there, publishes nothing and leaves the file the
link points at untouched. An archive of the deployment holds the data of the
deployment and nothing else.

The spool of the gateway is flat: its records are files of one directory, and
the tool of the gateway reads them the same way. A directory inside the spool
is therefore a structure nobody described, and the backup does not skip it —
a directory that were skipped would take its content out of the archive
without a word about it. The backup stops there and publishes nothing.

The files of the spool are copied into a private directory of the backup
before they are archived, and the archive is written from the copies: a file
of the spool is opened once, and the open file is compared with the entry of
the directory. A file that was replaced under the backup, and a link that
took the place of a file, are refused instead of archived, and the archive
never holds the content of a file that is somewhere else. The backup verifies
the archive it has written before it publishes it: a backup that cannot
verify its archive publishes nothing.

The copy of a file proves that the file did not change while it was read. The
directory of the spool is read once more after the copy, and the names are
compared: a record that appeared or that disappeared while the spool was
copied refuses the backup, because the archive would describe a spool that
is not the one of the deployment. A record that was truncated under the
backup is refused as well, because the copy of a part of a record is not a
record.

What the copy cannot prove is what happened to a file after it was copied:
the archive holds the record as it was copied, and a check of the files says
nothing about the directory of the spool as a whole. There is no atomic
snapshot of a directory here and no lock of the writer of the gateway: the
boundary of the backup is the one of the caller. The procedure of the backup
stops the writers of the deployment (the controller and the gateway) before
it copies anything, checks that no writer runs any more, and takes the
listing of the records of the gateway in the same boundary. The code of the
backup cannot prove that the writers were stopped and does not pretend to: it
refuses the changes of the spool that it can see, and it refuses the archive
whose listing and whose copies do not describe one spool.

The size of the content of an archive is bounded, and the bound is the one
the reading of an archive applies: a file of an archive holds no more than
4 GiB, and the whole content of an archive holds no more than 16 GiB. The
bound is applied while the archive is written and not only when it is read:
the database is measured right after the snapshot and before it is written
into the archive, every file of the spool is measured before it is copied, and
the content of the database and of the spool is counted together. A database
or a spool that does not fit stops the backup before the copy and before the
archive, and the disk of the operator does not hold a copy of it for nothing.
A file of the spool that grows while it is copied is refused as well: the
copy reads at most the size that was measured.

A backup that fails never leaves the deployment down. The archive that could
not be published under its own name is kept under its temporary name, and the
writers that were running before the backup are started again whatever the
failure was. The two are independent facts: the recovery point is kept, and
the deployment is up.

## The archive

A gzipped tar with three kinds of content:

```
manifest.json
controller/quota-router.db
bifrost/usage-outbox/<every file of the spool>
```

The archive holds files and nothing else. Every entry of the tar is a regular
file: a symbolic link, a hard link, a directory or a special file is refused
instead of being skipped, because an entry that is skipped is an entry the
manifest does not describe and the restore does not write, and the archive
would be read in one way by the check and in another by the restore. The
check and the restore apply one rule, so they cannot disagree about what an
archive holds.

The manifest names:

| Field | Meaning |
|---|---|
| `manifest_version` | the version of the shape of the manifest. It is written in every archive of this build, and it names the fields the reader may rely on. |
| `backup_id`, `created_at` | the identity and the moment of the backup |
| `controller.revision` | the commit the controller was built from |
| `controller.schema_version` | the schema version of the database |
| `bifrost.image`, `bifrost.digest` | the image of the gateway, by digest |
| `config.revision` | a checksum of the configuration files |
| `files[]` | every file of the archive with its size and its SHA-256 |
| `spool` | the records of the spool by kind: `pending`, `dead`, `reservation`, `corrupt` — the kinds of the gateway's own listing |
| `spool_present` | whether the deployment the backup was taken from had a gateway, and therefore a spool. It is written in every new archive. |

The presence of the spool of the gateway is a fact of its own. A deployment
with a gateway whose spool holds no record and a deployment without a gateway
look the same in the files of an archive, and a restore that cannot tell them
apart either refuses a restore it should publish or publishes a spool into a
deployment that has no gateway. The manifest says it in so many words
(`spool_present`). A manifest that says the deployment had no gateway and
that names a file of the spool is refused: it describes two archives at
once.

The version of the manifest names its shape, so that the reader never has to
guess it. This build speaks one shape only — the version it writes — and
every other version is refused with a message that names the reason, because
the way out of them is not the same:

| The version of the manifest | What it is | What the reader says |
|---|---|---|
| absent (`0`) | an archive of an older controller | the archive was made by an older controller: recreate the backup with the current controller, or upgrade the controller |
| negative | a damaged archive | the version is not a version: the archive is damaged |
| a version below this build (`1`) | a controller this build does not know | the archive is of a controller this build does not know |
| the version of this build (`2`) | the shape this build writes | the archive is read |
| a version above this build (`3`) | a newer controller | the archive is of a newer controller: read it with a newer controller |

A manifest of a version this build does not know is never read with a rule of
its own: the presence of the spool is not derived from the files of the
archive, and the fields of such a manifest are not looked at at all. The
same is true of a manifest of this version that does not say whether the
deployment had a gateway: the reader does not derive it from the files of the
archive, and an archive of the gateway and an archive of a deployment without
one are told apart by the field, never by a guess.

The presence of the spool is therefore decided in exactly one place in Go,
in the manifest of the archive, and the shell of the restore asks the
controller binary about it instead of reading the manifest itself. The two
answers are compared over the fixtures of the archive in the tests, so that
they cannot drift apart.

The manifest carries no secret and no request payload. A configuration file
carries the keys of the providers, so the configuration goes into the manifest
as a checksum and not as a file. The spool carries the usage of the attempts
— token counts, the model, the identity of the attempt — and never a prompt,
a response, a tool payload, a credential or a raw provider error.

## The restore

The restore writes into a **new** place first. The live volumes are never the
target of a restore.

```sh
cd deploy
sh ./restore-deployment.sh /srv/backups/deployment-20261215-120000-1234.tar.gz
```

The script verifies the archive, writes its content into a directory of its
own, verifies the restored database with `quota-controller verify-backup`,
lists the restored spool records with `outbox-admin list`, and prints what the
operator has to do to publish it. Nothing of the live deployment is touched.

The reader of the archive is the controller binary, and the shell of the
procedure never reads a manifest of its own. The steps of the restore are:

| Step | What it does | Who reads the archive |
|---|---|---|
| 1 | `quota-controller verify-deployment-backup <archive>` checks the archive as a whole: the shape of the tar, the version of the manifest, the files it names with their checksums, the presence of the spool and the schema of the database | the controller binary |
| 1a | `quota-controller verify-deployment-backup --spool-presence <archive>` answers the question the procedure needs — does the archive carry the spool of the gateway? — with the single word `yes` or `no` | the controller binary |
| 2 | `quota-controller restore-deployment --archive <archive> --out <dir>` writes the content of the archive into a new directory and publishes it under a name that replaces nothing | the controller binary |

The answer of step 1a is the answer of step 1: the same reader, the same
manifest and the same rule. An archive that the controller cannot read is
refused at step 1, before anything is written, and the answer of step 1a is
never given for it — a manifest that is not a document, a manifest without a
version, a manifest without the presence of the spool, a manifest whose
presence of the spool is not a yes or a no, a manifest that says there is no
spool and names one, and a manifest that carries a key twice are all refused
with the reason of the refusal.

The staged copy is published under a name of its own with one atomic step
that replaces nothing: a destination that is already there is refused, and
the content of another process is never removed. Where the filesystem cannot
publish a directory under a name that replaces nothing, the publication is
refused rather than emulated with a sequence of steps that only looks
atomic: a restore that destroys the content of another process is worse than
a restore that did not happen. The refusal names the way out of it: the
reason the kernel gave, the filesystem of the destination, the kernel of the
host, the filesystems that do support the publication (ext4 with kernel 3.15
and later, btrfs with kernel 3.17 and later, xfs with kernel 4.0 and later,
tmpfs with kernel 3.17 and later) and the directory of the stage, which
`QUOTA_ROUTER_RESTORE_DIR` chooses. The refusal is the default on every
platform, and there is no fallback that replaces an existing destination.
A kernel that does not know the publication at all is told apart from a
filesystem that does not know the flag: the first one is not fixed by another
filesystem, the second one is. The refusal of a kernel that does not know the
syscall names the filesystem of the destination, the kernel of the host and
the filesystems that do support the publication, but its way out is not to
look for a filesystem: no filesystem of that host can publish the restore,
and `QUOTA_ROUTER_RESTORE_DIR` does not change that. A refusal of the kernel
for a reason that is not known keeps the same diagnostics and does not blame
the filesystem of the destination, which may be innocent.

An archive that is incomplete or corrupt is refused at the first step, before
anything is written: a missing file, a file whose checksum does not match, a
file the manifest does not name, a manifest that is unreadable, or a database
of a newer schema than the binary that would read it. A manifest that carries
the same key twice is refused as well: the standard decoder keeps the last
value of a repeated key and says nothing about the conflict, and a manifest
that can be read in two ways describes two archives at once.

The archive is checked as a structure and not only as a set of files. The
manifest has to name the database of the controller: an archive without it
cannot be restored, so it is not an archive. The manifest has to name every
file of the archive exactly once, and every file it names has to be there with
the size and the checksum the manifest gives. A path that leaves the archive
is refused, and an archive with two manifests is refused as well, because the
meaning of such an archive is ambiguous. The absence of the gateway is not an
error: a deployment without a gateway has no spool, and the archive of one
carries none. The schema of the database is checked before anything is
written, so a restore of a newer database does not leave a staged copy that
the procedure then reports as a failure.

### Publishing it

The publication is the operator's decision, and it is one flag:

```sh
sh ./restore-deployment.sh /srv/backups/deployment-....tar.gz --publish
```

The publication is a procedure of three phases, and the phases are what make
it safe. The two stores live in two volumes, and no filesystem can rename
into two volumes at once, so the publication is two moves and the procedure
knows which of them it has done.

**A. Prepare.** The archive is verified and the schema of the database is
checked. The restore is staged into a directory of its own and both staged
stores are checked there: the database with `quota-controller verify-backup`
and the spool with the listing of the gateway. Then the writers are stopped,
and the safety copy of the current state is taken: the database with the
controller's own backup command, the spool as a copy of every file of it. The
safety copy is not best effort. It is verified, and the publication does not
begin until it is there: without it there is nothing to fall back to.

The archive and the target deployment are compared before the writers are
stopped and before anything live is touched, and the two have to match
exactly.

An archive that carries the spool of the gateway cannot be published into a
deployment that has no gateway: the spool would stay in the staged copy, the
deployment would run with an accounting that describes events it never
received, and the procedure would report a restore it did not publish. An
archive without a spool cannot be published into a deployment that has a
gateway either: the archive was taken from a deployment without one, the two
deployments do not describe the same history, and the records of the live
spool would be lost. Such a publication is refused with a message that names
the reason; the staged copy and the live volumes are both left as they are,
and the writers were never stopped.

The presence of the spool of the archive is the presence its manifest says
(`spool_present`). An archive of an older controller, whose manifest carries
no version, is refused before that question is asked: there is no rule that
reads the presence of the spool out of the files of such an archive. The
manifest is read by the controller binary and not by the script:
`quota-controller verify-deployment-backup --spool-presence` answers with the
single word `yes` or `no`, and the script believes that answer and uses it in
every step of the procedure. A script that read the manifest itself would be a
second rule about the same archive, and the two rules may disagree: an answer
that is neither `yes` nor `no` refuses the restore rather than guesses. The
content of the live spool is never looked at to make that decision: the
question is not what the deployment holds now, it is what the archive was
taken from. A deployment with a gateway and an archive whose spool is empty
are published: an empty spool is a state of the recovery point, and the
records that arrived after the backup are kept in the copy of the state
before the restore. A deployment without a gateway and an archive without a
spool are published as well.

**B. Publish.** The new database is written into the volume of the controller
next to the live one and verified there, and the new spool is written into the
volume of the gateway next to the live one and checked against the staged
one. Only then are the two stores replaced, each with a move inside its own
volume. The old state is kept next to the new one, so nothing of it is lost.
The two stores are checked once they are in place: a database that does not
open and a spool that does not hold the content of the archive are not the
state the archive describes, and such a failure is compensated like a failure
of the moves themselves.

**C. Failure and rollback.** A publication that fails half way is
compensated: both stores are put back the way they were from the safety
copies, and the compensation is checked before the writers are started again.
When the compensation fails, the writers stay stopped on purpose. A
deployment that runs with an accounting and a spool that do not belong
together is worse than a deployment that is down, and the message names the
copies that are kept and what the operator has to do.

**A restore never replays an inference request.** The spool holds the usage of
the attempts that were already made. The gateway delivers them to the
controller again after the restore, and the delivery is idempotent on
`(request_id, attempt)`: a redelivery of an attempt that the controller already
stored is ignored and is not counted twice. Nothing in the archive asks a
provider for anything.

## Filesystem, permissions and space

| Requirement | Why |
|---|---|
| A destination on a filesystem that supports the atomic publication that replaces nothing (ext4 with kernel 3.15 and later, btrfs with kernel 3.17 and later, xfs with kernel 4.0 and later, tmpfs with kernel 3.17 and later) | the publication of the staged restore is one atomic step that replaces nothing. A filesystem without it (FUSE, sshfs, virtiofs, an old kernel) refuses the publication and names the filesystem, the kernel and the way out: point `QUOTA_ROUTER_RESTORE_DIR` at a directory of a filesystem that supports it. |
| A destination that supports hard links | the publication of the archive is a hard link, so it never replaces another archive. A filesystem without hard links publishes nothing and keeps the verified archive under its temporary name, and the operator moves it into place by hand. |
| Free space for one full copy of the database and of the spool | the archive holds both. The snapshot of the database is written twice: once into the volume by `VACUUM INTO`, once into the archive. |
| Permission to run `docker compose` | the script drives the containers of the deployment. It needs no root on the host: the containers run as root for the file operations, and the archive is handed to the operator afterwards. |
| An archive nobody else can read | the archive is written `0600` and holds the accounting of the deployment. The directory of the backups is the operator's to keep. |

## Failure recovery

| Failure | What is left | What to do |
|---|---|---|
| the archive carries no version | nothing was staged and nothing was published; the message names that the archive was made by an older controller | recreate the backup with the current controller, or upgrade the controller |
| the backup fails | the deployment is running again on the state it had; nothing was published | fix the cause and run it again |
| the archive does not verify | nothing was published under a name; the temporary file is removed | take another backup; the cause is in the message |
| the restore fails while it prepares | the live stores are untouched and the deployment is running | fix the cause and run it again |
| the archive carries a spool and the deployment has no gateway | the staged copy and the live stores are both untouched, and the writers were never stopped | restore the archive into a deployment that has the gateway, or take the spool out of the archive by hand |
| the archive carries no spool and the deployment has a gateway | the staged copy and the live stores are both untouched, and the writers were never stopped | restore the archive into a deployment without the gateway, or take the spool of the live gateway out of the way by hand |
| the restore fails while it publishes | both stores are put back the way they were from the safety copies, and the deployment runs again on the state it had | fix the cause and run it again |
| the rollback of a failed publication fails | the writers stay stopped, the safety copies are kept and the message names them | put the stores back by hand from the safety copies, then start the writers |
| the deployment does not come back after the restore | the state is on the disk | start the services again and read the logs of the controller and of the gateway |

## The rehearsal

The procedure is proved by running it, not by describing it: the rehearsal
runs the two scripts against a deployment of its own, with deterministic data,
and checks what the procedure promises.

```sh
cd deploy
sh ./rehearse-deployment-restore.sh
```

The rehearsal builds the controller image and starts a controller of its own:
its own compose project, its own volumes, and no published port of its own on
a fixed number, so it runs beside a deployment that is up. The deployment of
the operator is never read and never written.

The gateway of the rehearsal is deployed as well, so the volume of its spool
is the real one and the shell path of the copy and of the publication of the
spool is the path that ships. The gateway itself is not started: it would
deliver the records of the rehearsal and take them out of the spool, and the
spool is what the rehearsal has to prove.

The deployment publishes the routing API on `127.0.0.1:8080`, and
`QUOTA_ROUTER_CONTROLLER_PORT` changes the published port. The rehearsal
leaves the variable empty, and the daemon then hands the container a free
port: the rehearsal never takes the port of the deployment it rehearses.

The run:

1. writes a usage report of a fixed request id — the deterministic data of
   the rehearsal;
2. writes a spool of its own into the volume of the gateway: a pending event,
   a dead letter, a reservation and the markers of them;
3. takes a backup and checks that the archive verifies, that the manifest
   names the revisions and the files of the archive, that the manifest counts
   the records of the spool by kind, and that the manifest carries nothing
   that looks like a secret;
4. checks that the archive holds every file of the spool: a backup that drops
   a record loses an undelivered event;
5. writes a second report and a record of its own into the live spool, so the
   live state and the archived state describe two different moments;
6. stages the restore and checks that the live database still holds both
   reports and that the live spool still holds its own record: the live
   volumes are not the target of a restore;
7. offers the restore an incomplete copy of the archive and checks that the
   restore refuses it and that the live state keeps its state;
8. publishes the restore and checks that the live database and the live spool
   are the archived ones: the report and the record that were written after
   the backup are gone and the archived ones are there;
9. checks that the publication replayed no inference request: the pending
   event of the archive is still pending and the history of the usage holds
   no row that the archive did not hold.

The deployment of the rehearsal is thrown away with its volume when the run
ends.

The rehearsal is the release rehearsal of the procedure: it runs before a
release, and CI runs the same script on every change, so the procedure that is
proved is the procedure that is shipped.

The redelivery of an attempt is proved by the integration test of the Go half
(`cmd/quota-controller/deployment_test.go`), which restores the pending and
the dead-letter records and proves that the redelivery of an attempt is not
counted twice. The shell half copies the spool of the gateway as it is on the
disk, file by file, and the rehearsal proves that the copy, the staging and
the publication of that copy work on the real volume of the gateway.

## What the procedure does not do

- It does not take an online snapshot of a running deployment. The writers are
  stopped.
- It does not restore the configuration, the secrets or the credentials. The
  manifest names them by checksum; the operator keeps them elsewhere.
- It does not replay an inference request.
- It does not discard an ambiguous reservation or a terminal-loss record. Every
  file of the spool is in the archive.
- It does not overwrite the only existing volume. The restore writes into a
  new place, and the publication moves the live state aside.
