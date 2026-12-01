# Help Center 0.2.0

Help Center is a full-screen mini app under `/support`; its independent version is in the frontend `app/features/support/manifest.json`. The host application version is unchanged by this release.

## Workflows

- Inbox: server search, category, priority, status, assignee/unassigned/mine filters and keyset pagination (50 cases per page). A direct case URL works even when it is outside the first inbox page.
- Case details: eligible active admin/support agents, assignment/transfer, category, priority, private cause and requester-visible resolution. Revision checks reject stale changes with 409. Revoking an agent clears assignments and future delivery authorization.
- Resolution: staff propose a resolution or close the case; the requester can reopen it and rate it 1–5 with feedback. New requester messages reopen resolved/closed cases. Reports use the latest closure after reopening and the first public staff reply.
- FAQ: create one idempotent draft from a resolved/closed case. It starts private and empty, so private chat, names and files are not copied into reusable advice. Review and publish through the existing knowledge editor.
- Reports: 7/30/90/365-day windows, case counts by status/category, unassigned open work, average rating, median first response and closure time. Counts include cases created within the selected period; no response/closure samples show no data.
- Incidents: admins publish/update investigating/monitoring/resolved announcements. Signed-in users see active announcements in Help Center. Recent resolved incidents remain available for seven days; the database records are retained.
- Guided help: `/support/guides` offers fixed role-appropriate deep links. Opening a guide requests the existing page tour in that tab with a 60-second lease. It never clicks controls or changes business records. Missing targets retain the tour engine's existing handling, and the ordinary tutorial button remains available.
- Image preparation: choose **Edit image before sending**, redact with opaque rectangles, crop, add arrows, and undo. Export creates a fresh PNG before upload; the original is not uploaded by this workflow. Server file validation and antivirus still apply to the exported file. Ordinary uploads remain available.
- Long chats use measured variable-height rendering after 150 loaded messages, while retaining cursor history and durable reconciliation.

## Content and retention

Migration 0175 installs ten **unpublished drafts**, paraphrased from the committed TA, lecturer and staff manuals. Each has a source manual link. Owners and review dates intentionally remain empty; an admin must verify the content and fill them before publishing. Staff can edit at `/support/knowledge?manage=1`.

Sent cases, messages, feedback and their attached files have **no automatic expiry**, as requested by the owner. The existing cleanup of unclaimed upload drafts after 24 hours remains enabled. Approved account erasure also scrubs case causes, resolutions and feedback, in addition to existing chat/file erasure. Backups still follow the deployment backup policy and must be protected separately.

## Deployment

Migrations 0174 and 0175 are additive. Apply runtime table and sequence grants after migrations in the hardened stack. Keep environment files, secrets, existing Compose overrides, persistent volumes and permissions intact.

Legacy Compose shares the app network, so nginx's default support upstream is `http://backend:8080`. Hardened Compose preserves separation between edge nginx and backend. A non-root, read-only `support-relay` connects edge and api networks and forwards only GET `/api/(v1|demo/w/[0-9]+)/support/events`; other API paths are 404 and mutating methods are denied. Backend session, account, scope and Origin guards still run. The renderer accepts only these two fixed upstream choices.

Deploy through Git only: review/back up VM differences, fingerprint configuration and permissions, commit/push, `git pull --ff-only`, compare local/remote/VM hashes, build from VM checkouts, then verify containers, public health/login and authenticated sockets. Do not overwrite a VM configuration mismatch or apply recovery stashes without review.

## Reproduction

Use only the dedicated disposable PostgreSQL test instance, never a production URL.

```sh
TEST_DATABASE_URL='postgres://ta_support_test:ta_support_test@127.0.0.1:55459/postgres?sslmode=disable' \
  SUPPORT_BACKUP_CONTAINER=ta-support-test go test -race ./internal/support ./internal/handler \
  -run 'TestSupport|TestCase|TestIncidents|TestKnowledge|TestAdvice|TestConcurrentEditRoutesStayCovered' -count=1
```

`TestSupportBrowser` is opt-in with `SUPPORT_BROWSER=1`. Additional modes:

- `SUPPORT_OPERATIONS_ONLY=1`: transfer, resolution, feedback, image raster verification, long history, reports, incidents, guided help and responsive screens.
- `SUPPORT_BROWSER_ENGINE=webkit`: use installed Playwright WebKit; this is an engine/mobile simulation, not certification on a physical iPhone.
- `SUPPORT_LOAD=1`: 100 distinct synthetic sessions/WebSockets, 10 messages/second for 60 seconds, exact durable message counts and latency evidence. The fixture trusts only its local synthetic proxy. Production rate limits are unchanged.
- `SUPPORT_PROXY=1`: a disposable restricted nginx relay reaches a synthetic backend. This fixture alone binds the API to all host interfaces so Docker Desktop can reach it; it contains only disposable synthetic users/data.

The backup roundtrip restores a synthetic database into another disposable database and verifies chat/case/draft data. It does not demonstrate production encrypted/offsite recovery or restore production files. Deployment backup-script tests use stub encryption and make no cryptography claim.

Run `/app/support-check -to <requested-email> -actor-email <operator-email>` to preview, then add `-send` only for the explicitly requested recipient. A live test must use the deployed application SMTP/template/audit path and record relay acceptance; inbox receipt still requires recipient verification. Do not place SMTP secrets in test artifacts.

## Submitted error report email

Messages submitted by the error modal carry `problem_report: true`. The backend validates the report structure and atomically inserts a routing-only job in `support_problem_report_email` alongside the message. Ordinary chat, internal notes, and empty tickets do not enqueue this notice. The designated inbox is `supphitan.p@kkumail.com`; it does not need an application account to receive the notice, but viewing the linked ticket requires desk authorization.

The email contains a generic new-report notice, ticket ID and authenticated ticket link, without the description, diagnostic payload or attachments. The production worker uses the normal SMTP mailer, templates and delivery audit (`source=support_problem_report`). Demo workers never send it. Failures retry with increasing delays up to 30 minutes; disabled SMTP defers for 30 seconds without consuming attempts. Client retries reuse the message/job, and concurrent workers lease jobs. SMTP acceptance followed by a process crash can still cause a duplicate (at-least-once delivery). Migration 0176 is required before enabling the new frontend. Inspect `sent_at`, `attempts`, `available_at` and `lease_until` for pending delivery; SMTP acceptance does not prove inbox receipt.
