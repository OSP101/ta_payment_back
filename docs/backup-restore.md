# Staff database backup and restore

Open Settings → สำรองข้อมูล/กู้คืน. Admin and staff accounts use their own
authenticator code to export, or to confirm a restore. SMTP must be configured;
disabled mail delivery never counts as successful backup delivery.

Export sends an AES-256 encrypted ZIP, its password, and creation details to the
acting account's current email address. The browser receives metadata only.
The archive contains `database.json` (encrypted data) and `manifest.json`
(readable, authenticated metadata for the confirmation dialog). Metadata includes
the creator, creation time, server hostname, application URL, client IP and user
agent. A browser cannot reliably supply the client's computer hostname.

The ZIP is limited to 18 MiB to leave space for MIME/base64 in a 25 MB message;
uncompressed database JSON is limited to 128 MiB. A relay or mailbox with a lower
limit can reject delivery. SMTP acceptance is reported as success; final mailbox
delivery cannot be guaranteed by the application.

## Scope

- Database records only. Uploaded files, generated PDFs, audit archive files,
  environment files, secrets, Compose and persistent volumes require the existing
  infrastructure backup procedure. Restoring database references does not recreate
  deleted document files.
- Audit logs, TDBM sync logs, holiday reminder logs and support activity include
  only the 72 hours preceding creation. Work logs, financial records and immutable
  calculation snapshots are retained in full. Export does not delete live logs.
- Sessions, MFA challenges/recovery codes, share links, delivery queues, file GC
  queues, edit concurrency state, presence and rate buckets are not replayed.
  This prevents resurrecting credentials, resending old emails or deleting files
  as a side effect of restoring an older snapshot.
- All users log in again after restore, using the credentials and authenticator
  configuration in that backup. Generate fresh MFA recovery codes afterwards.
  Anti-replay counters are advanced to at least the restore time.

## Restore guarantees and prerequisites

ClamAV must be configured and available for imports. Each preview scans the
uploaded ZIP before reading metadata. Each restore scans the ZIP again, verifies
its signature/password/digest, then scans the decrypted `database.json` before
parsing its records, taking database locks, sending the safety email, or replacing
any data. Encrypted ZIP contents cannot be inspected during the initial ZIP scan;
the confirmation dialog describes the second scan explicitly. Detections return
422; a disabled or unavailable scanner returns 503. Both are audited without
recording file contents or ZIP passwords. Export remains available independently
of import scanning. Existing archive size/decompression limits still apply.

Only archives signed by the same installation are accepted. Keep `PII_ENC_KEY`,
`TOTP_ENC_KEY`, `TA_DOCS_ENC_KEY` and the primary `APP_BASE_URL` stable. Keys are
never put in the archive. Column definitions, constraints and the migration version list must
match the live schema; cross-version restores require a separate migration plan.
No uploaded SQL is executed and no ZIP entries are extracted to disk.

The application database role must be allowed to set `session_replication_role`
and own the restored tables/sequences. The UI disables restore when the parameter
privilege is missing. A DBA may grant the parameter privilege on PostgreSQL 15+
to the existing application owner after reviewing that privilege. The application
does not grant privileges automatically.

Restore validates the manifest, ZIP password and authenticated data before
replacement. Ordinary HTTP requests on the application process are drained and
new requests receive 503 during replacement. A database advisory lock serializes
backup/restore operations. Access-exclusive locks on every application table
protect the interval between the safety snapshot and commit, including writes
from background jobs. Run a single API process during restore; the HTTP drain
does not coordinate other application replicas.

While holding those locks, restore sends an encrypted safety copy of the current
database to the restorer's current email. If generation or SMTP acceptance fails,
restore stops before truncating anything. This safety copy uses the same three-day
system-log policy as manual exports.

Replacement, explicit validation of every foreign key, transactional sequence
restarts, TOTP counter updates and the restore audit event commit together. An
error rolls the transaction back, including trigger mode and sequence restarts.
The safety email may still exist after a rollback and can be kept for recovery.
The restore audit note retains the original actor ID/email even if that account
did not exist in the restored database. The database operations have a 50-second
request deadline to fit within the API's existing 60-second response timeout.

## Verification

With an isolated PostgreSQL test server configured via `TEST_DATABASE_URL`:

```sh
go test ./internal/service ./internal/handler -run TestDatabaseBackup -count=1 -v
```

The tests exercise the real schema and SMTP protocol: encrypted export and
restore, preview details, log filtering, complete work logs, delivery to the actor,
the safety copy, SMTP rejection, invalid-reference rollback, cleared credentials,
sequence reuse, role checks and maintenance gating. Database tests skip when no
isolated test server is configured; archive correctness tests still run.
