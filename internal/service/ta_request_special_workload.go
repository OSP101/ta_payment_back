package service

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const gradSpecialWeeklyMinimum = 10.0

// The monthly special-track allowance requires ten declared hours across the
// same TA's special sections in this course. Regular hours cannot satisfy it;
// simultaneous sections remain separate declarations for this eligibility rule.
func graduateSpecialMinimum(hasSpecial bool, hours float64, name string) error {
	if hasSpecial && hours < gradSpecialWeeklyMinimum-0.001 {
		return Invalid(fmt.Sprintf("%s ภาระงานภาคพิเศษรวม %.2f ชม./สัปดาห์ ต้องไม่น้อยกว่า 10 ชม./สัปดาห์ รวมเฉพาะภาคพิเศษทุก Section ในวิชานี้ จึงจะรับค่าตอบแทนเหมาจ่ายรายเดือนได้ และภาระงานรวมทุกภาคต้องไม่เกิน 20 ชม./สัปดาห์", name, hours))
	}
	return nil
}

func validateGraduateSpecialMinimum(ctx context.Context, q querier, ids []uuid.UUID, per map[uuid.UUID]WorkloadInput, level, name string) error {
	if level != "master" && level != "phd" {
		return nil
	}
	var special []uuid.UUID
	if err := q.QueryRow(ctx, `SELECT COALESCE(array_agg(id), '{}'::uuid[]) FROM sections WHERE id=ANY($1) AND track='special'`, ids).Scan(&special); err != nil {
		return err
	}
	return graduateSpecialMinimum(len(special) > 0, declaredWeeklyTotal(special, per, level), name)
}

// Called after a proposed single-section edit, inside the same transaction.
// A failure rolls back the edit, audit and snapshots together.
func validateEditedGraduateWorkload(ctx context.Context, tx pgx.Tx, requestID, taID uuid.UUID, level, name string) error {
	if level != "master" && level != "phd" {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT a.section_id, COALESCE(a.cotaught_group,0),
	 COALESCE(w.help_teach_hrs,0), COALESCE(w.prep_hrs,0), COALESCE(w.grade_hrs,0), COALESCE(w.other_hrs,0)
	 FROM ta_request_assignments a LEFT JOIN ta_workload_forms w ON w.assignment_id=a.id
	 WHERE a.request_id=$1 AND a.ta_id=$2 ORDER BY a.section_id`, requestID, taID)
	if err != nil {
		return err
	}
	var ids []uuid.UUID
	per := map[uuid.UUID]WorkloadInput{}
	groups := map[uuid.UUID]int{}
	for rows.Next() {
		var id uuid.UUID
		var group int
		var w WorkloadInput
		if err := rows.Scan(&id, &group, &w.HelpTeachHrs, &w.PrepHrs, &w.GradeHrs, &w.OtherHrs); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
		per[id] = w
		groups[id] = group
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := validateGraduateSpecialMinimum(ctx, tx, ids, per, level, name); err != nil {
		return err
	}
	var version int
	if err := tx.QueryRow(ctx, `SELECT workload_rule_version FROM ta_requests WHERE id=$1`, requestID).Scan(&version); err != nil {
		return err
	}
	total := declaredWeeklyTotal(ids, per, level)
	if version == 1 {
		total = billableWeeklyTotal(ids, per, groups, level)
	}
	if total > gradWeeklyHourCap+0.001 {
		return Invalid(fmt.Sprintf("%s ภาระงานรวม %.2f ชม./สัปดาห์ เกิน 20 ชม./สัปดาห์", name, total))
	}
	return nil
}
