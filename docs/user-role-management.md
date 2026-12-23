# Changing user roles

An active administrator uses **จัดการผู้ใช้ → การจัดการเพิ่มเติม → เปลี่ยนสิทธิ์การใช้งาน** on another active account. Review the current and proposed roles, enter a 5–1,000 character reason and a fresh authenticator TOTP code, then confirm. Existing work, financial records and documents keep their original user ID.

`GET /users/:id/role-change` returns the current roles, account status, live administrator count and outstanding-duty warnings. `POST /users/:id/roles` accepts `roles`, `expected_roles`, `reason` and `code`. The server checks live administrator authority, refuses self changes and stale role snapshots, and requires at least one valid, distinct role. Profile `PATCH /users/:id` refuses `roles`; it cannot bypass this workflow.

Removing a TA or lecturer role requires resolving current duties first. Adding another role while retaining the original duty role is permitted. Completed, exported financial history remains intact and does not itself prevent a change. Duty creation holds shared user-row locks and checks current roles before commit so it cannot assign work using a role removed concurrently.

Role changes, session revocation and the `user.roles.update` audit record commit in one transaction. The audit retains the actor, timestamp, old/new account snapshots including roles, and the reason. Authenticator codes are never placed in the audit record. All previous sessions of the affected account are revoked; the account must sign in again.

Role removal, account deactivation and approved data deletion share a transaction-scoped administration lock. They count only active, non-deleted administrators and refuse any operation that would remove the last one. No database migration is required.

## Verification

Use an explicitly configured disposable PostgreSQL server via `TEST_DATABASE_URL`; the harness creates and drops test databases. Never point this at the application database.

```sh
go test ./internal/service ./internal/handler -run 'Test(ChangeRoles|RoleRemoval|LastAdmin|Deactivate|RoleChange|UserRoles|UserUpdate|ReviewDeletion)' -count=1
```

In the frontend checkout, `npm run test:user-roles:browser` exercises the real screen with mocked HTTP responses: successful changes, pending duties, the last administrator, conflicting edits, failed context loading, staff restrictions and self restrictions. It does not modify real accounts.
