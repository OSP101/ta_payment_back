# Staff management of administrative positions (1.2.52)

Staff and administrators can maintain the executive roster in Settings → Administrative positions (`/staff/settings?tab=admins`).

- `GET /api/v1/settings/admin-officers?include_inactive=1` reads the roster and its edit snapshot.
- `POST /api/v1/settings/admin-officers` creates a position when `id` is omitted, or updates an existing position when `id` is supplied. `title` is trimmed and limited to 255 Unicode characters. An active position requires a valid linked account; a vacant position must be inactive.
- `DELETE /api/v1/settings/admin-officers/:id` deletes a position after the client confirms. Foreign-key references from official documents prevent deletion; deactivate the position instead.

Writes require staff/admin authorization and the current `X-Edit-Views` snapshot. Names and academic prefixes come from the linked account. Active-holder uniqueness remains enforced. Position names continue to determine signing authority; active position membership determines executive access.

Create, update and delete are audited atomically with before/after snapshots (`admin_officer.create`, `.update`, `.delete`). Existing `.reassign` history remains readable. No schema migration is required.

Validation includes real PostgreSQL service tests, HTTP tests through the mounted API (staff/admin success, TA/lecturer/anonymous rejection), and desktop/mobile browser tests. Baseline dashboard fixture and course-code route coverage test failures are unrelated and reproduced on commit 23eff3b before this release.
