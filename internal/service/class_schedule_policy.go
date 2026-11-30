package service

// requiresClassScheduleSQL exempts only master's and doctoral students. Unknown
// levels still follow the undergraduate rule. userID is a trusted SQL expression.
func requiresClassScheduleSQL(userID string) string {
	return "NOT EXISTS (SELECT 1 FROM users schedule_owner WHERE schedule_owner.id = " + userID + " AND schedule_owner.study_level IN ('master','phd'))"
}
