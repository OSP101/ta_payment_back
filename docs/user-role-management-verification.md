# Role management verification — 23 December 2026

Scope: acceptance items 1 and 2. This report records the pre-deployment checks. No application-data migration or production-account changes were performed during these tests. Pre-existing working-tree changes were preserved. Deployment evidence is recorded separately.

## Passed

- 26 test cases/subtests in the focused account, role, session and deletion suite, using disposable PostgreSQL 16 databases; no skips.
- Real mounted API routes: admin-only context/change endpoints, missing TOTP refusal, successful role change, old-session rejection, refusal of role changes through profile PATCH, and the last-admin deactivation error.
- Role validation, live administrator authority, self-change restrictions, inactive/deleted accounts, stale expected roles, TOTP rejection/replay, old/new role audit snapshots and reasons, and preservation of account identity and work history.
- Duty removal checks for current TA/lecturer assignments, approved unpaid work, completed exported history and closed unclaimed drafts. Concurrent duty creation is observed before a role can be removed.
- Transaction rollback when the audit insert fails: roles/account status and session revocation remain unchanged.
- Concurrent role changes, deactivations, mixed changes and approved deletions retain one active administrator. Concurrency tests also passed under `-race -count=3`.
- Seven browser scenarios using the real users screen with mocked HTTP: success, pending duties, last administrator, stale role conflict, context-load failure, staff restrictions and self restrictions.
- Frontend production build and TypeScript checks; Go package compilation and vet for the affected packages.

## Existing failures outside this change

The broader related regression run passed 160 test cases/subtests and failed four. These were reproduced without the new role-management implementation:

1. `TestWindowNotice_OneMailListingEveryCourse_OnlyForLecturersWithACourse` — sends no notice where one is expected.
2. `TestWindowNotice_LecturerAttachedMidWindowGetsOneMail` — the expected open-window notice is missing.
3. `TestCancel_OtherLecturerStillRefused` — returns an ordinary error where the test expects a typed 403 error.
4. `TestExistingCourseMergeRealTerm2WithTDBMAndApprovedRequests` — the local registrar workbook yields different course codes from those expected by the test.

The first three also fail on clean commit `ba96d14`. The fourth was reproduced with the working-tree changes that existed before this task and the same registrar workbook, supplied through `MERGE_REAL_REGISTRAR_FILE`.

`TestCatalogCoversEveryAuditedAction` also fails on clean `ba96d14`: ten existing audit actions lack catalog entries. The new `user.roles.update` action has its own catalog entry and is not among the missing actions. These unrelated failures have not been changed as part of acceptance items 1 and 2.
