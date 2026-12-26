# Request workload rules and retained calculation inputs

New requests created by the application use `ta_requests.workload_rule_version = 2`.
For eligibility, sum each section's declared workload for the TA's level, including
sections taught simultaneously. Graduate special-track monthly compensation requires at least 10 declared
hours/week, summed across only the same TA's special sections in the course.
Regular hours cannot satisfy this minimum. The overall limit across both tracks
remains 20 hours/week. Graduate regular-only hourly requests have no 10-hour
minimum; undergraduates still need a positive total and per-section caps.
This scope was explicitly confirmed by the requester on 2026-12-26.
Payable-time feasibility, worklogs, rates, estimates, and settlement keep their
existing shared-session billing rules. A declared workload total is not a promise
of payable hours. In particular, graduate special-track payment remains a lump sum.

Version 1 is the migration default for every existing request. Rechecks and adding
sections to an existing request retain that version. No migration recalculates
historical decisions, amounts, workloads, or worklogs. Old clients inserting requests
without a version also keep version 1 during a rolling deployment.

## Retained evidence

`ta_request_calculation_snapshots` stores immutable JSON inputs in the same
transaction as the operation. A failure to store evidence rolls the operation back.
The application records submission before clash handling, the initial decision,
and before/after workload edits and section additions. Workloads remain separate
per section; deduplication never overwrites the original declaration.

New snapshots record `graduate_min: null`, `graduate_special_min: 10`,
`graduate_special_min_scope: special_sections_per_ta_per_course` and
`graduate_max: 20`; existing snapshots
retain their original thresholds. The current special-track minimum and 20-hour ceiling apply when a
request is next validated, including existing requests. Stored decisions are not
proactively recalculated and historical snapshots are never rewritten.

Each snapshot contains its schema version, workload rule version, billing rule
identifier, eligibility thresholds, request/decision state, assignments and co-taught
groups, every workload field and description, section schedules, course/term,
TA class schedules, and the pay-rate version in force at capture time. The original
submission snapshot remains unchanged if live schedules, rates, or workloads change.
Older requests have no invented historical snapshot: their first future edit records
a baseline of what is actually available at that time. Existing workload edit audit
entries also retain before/after values.

Inspect evidence using read-only SQL (parameter `$1` is the request UUID):

```sql
SELECT id, event, created_at, inputs
FROM ta_request_calculation_snapshots
WHERE request_id = $1
ORDER BY created_at, id;
```

For a future rule correction, export these inputs, implement a separate versioned
calculator, and compare its results with the recorded decision and original
worklogs before approving any adjustments. Do not overwrite evidence or change
historical request versions to simulate a different policy. This change provides
source evidence, not a staff-facing recalculation or payment-adjustment tool.
Actual historical payments must additionally be reconciled with original worklogs,
claim documents, and their existing audit trail. Continue normal database backups;
append-only guards do not replace backups or protect against a database owner.

## Deployment and rollback

Apply migration 0162, deploy the backend, then deploy the frontend. This avoids
showing the new form total while the old backend still uses counted-once eligibility.
Release 1.2.55 adds the special-track minimum in application validation only;
it needs no new migration. Create, whole-request edit, section addition, single
section workload edits and explicit decision rechecks enforce the minimum.
Failed mutations roll back as a unit. Existing payments and stored decisions
are not automatically rewritten.

Snapshot UPDATE, DELETE, and TRUNCATE are rejected by database triggers. Their
request FK prevents deleting a request that still has retained evidence. Migration
rollback refuses to erase snapshots or version-2 requests; use a reviewed forward
migration to correct rules while preserving history. Rolling application code back
also requires care: older code cannot interpret version-2 requests correctly.
