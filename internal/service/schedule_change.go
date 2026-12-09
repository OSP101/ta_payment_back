package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/support"
)

const scheduleProgressReason = "มีการส่งบันทึกเวลาแล้ว ไม่สามารถแก้ไขตารางเรียนหรือยกเลิกคำร้องได้"
const scheduleRequestRequired = "ออกใบแต่งตั้งแล้ว ต้องยื่นคำร้องแก้ไขตารางเรียนพร้อมหลักฐาน PDF จาก REG ผ่านศูนย์ช่วยเหลือ"

func termAppointmentIssued(ctx context.Context, q querier, user, term uuid.UUID) (bool, error) {
	var issued bool
	err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM appointment_order_items i JOIN teaching_courses tc ON tc.id=i.teaching_course_id WHERE i.ta_id=$1 AND tc.term_id=$2)`, user, term).Scan(&issued)
	return issued, err
}
func lockScheduleChange(ctx context.Context, tx pgx.Tx, user, term uuid.UUID) error {
	if err := lockTermRequests(ctx, tx, term); err != nil {
		return err
	}
	if err := lockRelatedTimetables(ctx, tx, user, term); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,7))`, "ta_class_schedules/"+user.String()+"/"+term.String())
	return err
}

type ScheduleChangeAccess struct {
	NeedsResubmission bool       `json:"needs_schedule_resubmission"`
	ResubmissionID    *uuid.UUID `json:"schedule_resubmission_id,omitempty"`
	AppointmentIssued bool       `json:"appointment_issued"`
	CanCancel         bool       `json:"can_cancel_change"`
	CanRequest        bool       `json:"can_request_change"`
	Reason            string     `json:"change_lock_reason"`
}

func (s *WorkloadService) ScheduleChangeAccess(ctx context.Context, user, term uuid.UUID) (ScheduleChangeAccess, error) {
	var out ScheduleChangeAccess
	var err error
	out.AppointmentIssued, err = termAppointmentIssued(ctx, s.pool, user, term)
	if err != nil {
		return out, err
	}
	cancelReason, e := s.ScheduleLockedReason(ctx, user, term)
	if e != nil {
		return out, e
	}
	out.CanCancel = cancelReason == ""
	out.ResubmissionID, err = pendingScheduleResubmission(ctx, s.pool, user, term)
	if err != nil {
		return out, err
	}
	out.NeedsResubmission = out.ResubmissionID != nil
	if out.NeedsResubmission && out.Reason == "" {
		out.Reason = scheduleResubmissionReason
	}
	out.CanRequest = out.AppointmentIssued && out.Reason == ""
	out.CanCancel = out.CanCancel && out.CanRequest
	return out, nil
}

type ScheduleChangeInput struct {
	ClientID   uuid.UUID    `json:"client_id"`
	TermID     uuid.UUID    `json:"term_id"`
	CourseCode string       `json:"course_code"`
	Action     string       `json:"action"`
	Reason     string       `json:"reason"`
	Proposed   []ClassBlock `json:"proposed_blocks"`
}
type ScheduleChangeRequest struct {
	ChangeLockReason string       `json:"change_lock_reason,omitempty"`
	ID               uuid.UUID    `json:"id"`
	RequesterID      uuid.UUID    `json:"requester_id"`
	TermID           uuid.UUID    `json:"term_id"`
	TicketID         uuid.UUID    `json:"ticket_id"`
	CourseCode       string       `json:"course_code"`
	Action           string       `json:"action"`
	Reason           string       `json:"reason"`
	Original         []ClassBlock `json:"original_blocks"`
	Proposed         []ClassBlock `json:"proposed_blocks"`
	EvidenceID       uuid.UUID    `json:"evidence_id"`
	EvidenceSHA256   string       `json:"evidence_sha256"`
	Status           string       `json:"status"`
	DecisionReason   string       `json:"decision_reason"`
	CreatedAt        time.Time    `json:"created_at"`
	DecidedAt        *time.Time   `json:"decided_at"`
}

func loadChangeClasses(ctx context.Context, tx pgx.Tx, user, term uuid.UUID) ([]ClassBlock, error) {
	rows, err := tx.Query(ctx, `SELECT id,COALESCE(course_code,''),COALESCE(course_name,''),COALESCE(kind,''),COALESCE(sec_no,''),COALESCE(course_label,''),day_of_week,start_time::text,end_time::text,COALESCE(note,''),is_wba FROM ta_class_schedules WHERE user_id=$1 AND term_id=$2 ORDER BY id`, user, term)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ClassBlock{}
	for rows.Next() {
		var b ClassBlock
		b.TermID = term
		if err := rows.Scan(&b.ID, &b.CourseCode, &b.CourseName, &b.Kind, &b.SecNo, &b.CourseLabel, &b.DayOfWeek, &b.StartTime, &b.EndTime, &b.Note, &b.IsWBA); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
func selectChangeCourse(all []ClassBlock, code string) []ClassBlock {
	out := []ClassBlock{}
	for _, b := range all {
		if b.CourseCode == code {
			out = append(out, b)
		}
	}
	return out
}
func proposedChange(original []ClassBlock, in ScheduleChangeInput) ([]ClassBlock, error) {
	if in.Action == "delete" {
		if len(in.Proposed) > 0 {
			return nil, Invalid("คำร้องลบวิชาต้องไม่มีคาบใหม่")
		}
		return []ClassBlock{}, nil
	}
	if in.Action != "edit" || len(in.Proposed) != len(original) {
		return nil, Invalid("ต้องระบุคาบเรียนเดิมของวิชาที่ขอแก้ไขให้ครบ")
	}
	byID := map[string]ClassBlock{}
	for _, b := range in.Proposed {
		if _, ok := byID[b.ID]; ok {
			return nil, Invalid("คาบเรียนซ้ำ")
		}
		byID[b.ID] = b
	}
	out := []ClassBlock{}
	for _, old := range original {
		b, ok := byID[old.ID]
		if !ok || b.CourseCode != old.CourseCode || b.IsWBA != old.IsWBA {
			return nil, Invalid("แก้ไขได้เฉพาะวิชาที่เลือกจากตารางเรียนปัจจุบัน")
		}
		start, okS := parseHM(b.StartTime)
		end, okE := parseHM(b.EndTime)
		if b.DayOfWeek < 0 || b.DayOfWeek > 6 || !okS || !okE || start >= end || !classSecNoRe.MatchString(b.SecNo) || len(b.SecNo) > classSecNoMax {
			return nil, Invalid("วัน เวลา หรือกลุ่มเรียนที่ขอแก้ไขไม่ถูกต้อง")
		}
		old.DayOfWeek = b.DayOfWeek
		old.StartTime = fmt.Sprintf("%02d:%02d:00", start/60, start%60)
		old.EndTime = fmt.Sprintf("%02d:%02d:00", end/60, end%60)
		old.SecNo = b.SecNo
		out = append(out, old)
	}
	if reflect.DeepEqual(out, original) {
		return nil, Invalid("ข้อมูลที่ขอแก้ไขยังเหมือนตารางเรียนเดิม")
	}
	return out, nil
}
func (s *WorkloadService) CreateScheduleChange(ctx context.Context, user uuid.UUID, in ScheduleChangeInput, evidence support.Attachment, sha string) (ScheduleChangeRequest, bool, error) {
	var out ScheduleChangeRequest
	in.Reason = strings.TrimSpace(in.Reason)
	in.CourseCode = strings.TrimSpace(in.CourseCode)
	if in.ClientID == uuid.Nil || in.TermID == uuid.Nil || in.CourseCode == "" || len(in.CourseCode) > classCourseCodeMax || in.Reason == "" || utf8.RuneCountInString(in.Reason) > 2000 || len(in.Proposed) > maxClassBlocksPerTerm || len(sha) != 64 {
		return out, false, Invalid("กรุณาระบุวิชา เหตุผล และหลักฐานตารางเรียน PDF จาก REG ให้ครบ")
	}
	if evidence.MIME != "application/pdf" || evidence.Key == "" {
		return out, false, Invalid("ต้องแนบไฟล์ PDF ตารางเรียนจากระบบ REG")
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return out, false, err
	}
	defer tx.Rollback(ctx)
	if err = lockScheduleChange(ctx, tx, user, in.TermID); err != nil {
		return out, false, err
	}
	var raw []byte
	err = tx.QueryRow(ctx, `SELECT row_to_json(r) FROM ta_schedule_change_requests r WHERE id=$1`, in.ClientID).Scan(&raw)
	if err == nil {
		if err = json.Unmarshal(raw, &out); err != nil {
			return out, false, err
		}
		if out.RequesterID != user || out.TermID != in.TermID || out.CourseCode != in.CourseCode || out.Action != in.Action || out.Reason != in.Reason || out.EvidenceSHA256 != sha {
			return out, false, Conflict("ข้อมูลคำร้องเดิมไม่ตรงกัน กรุณาเริ่มคำร้องใหม่")
		}
		p, e := proposedChange(out.Original, in)
		if e != nil || !reflect.DeepEqual(p, out.Proposed) {
			return out, false, Conflict("ข้อมูลคำร้องเดิมไม่ตรงกัน")
		}
		return out, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, false, err
	}
	var isTA bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM user_roles WHERE user_id=$1 AND role='ta')`, user).Scan(&isTA); err != nil {
		return out, false, err
	}
	if !isTA {
		return out, false, ErrForbidden
	}
	issued, err := termAppointmentIssued(ctx, tx, user, in.TermID)
	if err != nil {
		return out, false, err
	}
	if !issued {
		return out, false, Conflict("ยังไม่ออกใบแต่งตั้ง กรุณาติดต่อเจ้าหน้าที่ผ่านช่องทางปกติเพื่อรีเซ็ตข้อมูล")
	}
	if pending, e := pendingScheduleResubmission(ctx, tx, user, in.TermID); e != nil {
		return out, false, e
	} else if pending != nil {
		return out, false, Conflict(scheduleResubmissionReason)
	}
	all, err := loadChangeClasses(ctx, tx, user, in.TermID)
	if err != nil {
		return out, false, err
	}
	original := selectChangeCourse(all, in.CourseCode)
	if len(original) == 0 {
		return out, false, Invalid("รหัสวิชาต้องอยู่ในตารางเรียนปัจจุบันของคุณเท่านั้น")
	}
	proposed, err := proposedChange(original, in)
	if err != nil {
		return out, false, err
	}
	var pending bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_schedule_change_requests WHERE requester_id=$1 AND term_id=$2 AND course_code=$3 AND status='pending')`, user, in.TermID, in.CourseCode).Scan(&pending); err != nil {
		return out, false, err
	}
	if pending {
		return out, false, Conflict("มีคำร้องวิชานี้รอเจ้าหน้าที่ตรวจสอบอยู่แล้ว")
	}
	title := "คำร้องแก้ไขตารางเรียน " + in.CourseCode
	if in.Action == "delete" {
		title = "คำร้องลบวิชาจากตารางเรียน " + in.CourseCode
	}
	var year, semester int
	if err = tx.QueryRow(ctx, `SELECT academic_year,semester FROM academic_terms WHERE id=$1`, in.TermID).Scan(&year, &semester); err != nil {
		return out, false, err
	}
	title = fmt.Sprintf("%s · %d/%d", title, semester, year)
	ticket, err := support.OpenRequestTx(ctx, tx, user, in.ClientID, title, "/ta/schedule", title+"\nเหตุผล: "+in.Reason+"\nแนบหลักฐาน PDF ตารางเรียนจากระบบ REG กรุณาตรวจสอบคำร้องก่อนกดยืนยัน", evidence)
	if err != nil {
		return out, false, err
	}
	if err = tx.QueryRow(ctx, `INSERT INTO ta_schedule_change_requests(id,requester_id,term_id,ticket_id,course_code,action,reason,original_blocks,proposed_blocks,evidence_id,evidence_sha256) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11) RETURNING row_to_json(ta_schedule_change_requests)`, in.ClientID, user, in.TermID, ticket, in.CourseCode, in.Action, in.Reason, original, proposed, evidence.ID, sha).Scan(&raw); err != nil {
		return out, false, err
	}
	if err = json.Unmarshal(raw, &out); err != nil {
		return out, false, err
	}
	if err = s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "ta_schedule_change.requested", Entity: "ta_schedule_change_request", EntityID: out.ID.String(), After: out}); err != nil {
		return out, false, err
	}
	return out, true, tx.Commit(ctx)
}
func (s *WorkloadService) ListScheduleChanges(ctx context.Context, user, term uuid.UUID) ([]ScheduleChangeRequest, error) {
	rows, err := s.pool.Query(ctx, `SELECT row_to_json(r) FROM ta_schedule_change_requests r WHERE requester_id=$1 AND term_id=$2 ORDER BY created_at DESC LIMIT 100`, user, term)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ScheduleChangeRequest{}
	for rows.Next() {
		var raw []byte
		var r ScheduleChangeRequest
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
func (s *WorkloadService) ScheduleChangeForTicket(ctx context.Context, actor, ticket uuid.UUID) (*ScheduleChangeRequest, error) {
	if _, err := support.New(s.pool).Access(ctx, actor, ticket); err != nil {
		return nil, ErrForbidden
	}
	var raw []byte
	err := s.pool.QueryRow(ctx, `SELECT row_to_json(r) FROM ta_schedule_change_requests r WHERE ticket_id=$1`, ticket).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var r ScheduleChangeRequest
	err = json.Unmarshal(raw, &r)
	if err != nil {
		return nil, err
	}
	if pending, e := pendingScheduleResubmission(ctx, s.pool, r.RequesterID, r.TermID); e != nil {
		err = e
	} else if pending != nil {
		r.ChangeLockReason = scheduleResubmissionReason
	}
	return &r, err
}
func (s *WorkloadService) DecideScheduleChange(ctx context.Context, actor, ticket uuid.UUID, decision, reason string) error {
	r, err := s.ScheduleChangeForTicket(ctx, actor, ticket)
	if err != nil {
		return err
	}
	if r == nil {
		return NotFound("ไม่พบคำร้องแก้ไขตารางเรียน")
	}
	reason = strings.TrimSpace(reason)
	if decision != "approved" && decision != "rejected" && decision != "cancelled" {
		return Invalid("ผลพิจารณาไม่ถูกต้อง")
	}
	if utf8.RuneCountInString(reason) > 2000 || decision == "rejected" && reason == "" {
		return Invalid("กรุณาระบุเหตุผลที่ปฏิเสธคำร้อง")
	}
	if decision == "cancelled" {
		if r.RequesterID != actor {
			return ErrForbidden
		}
	} else {
		m, e := support.New(s.pool).Meta(ctx, actor)
		if e != nil || !m.Desk {
			return ErrForbidden
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err = lockScheduleChange(ctx, tx, r.RequesterID, r.TermID); err != nil {
		return err
	}
	if decision != "cancelled" {
		var desk bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users u WHERE u.id=$1 AND u.is_active AND u.deleted_at IS NULL AND (EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='admin') OR (EXISTS(SELECT 1 FROM user_roles WHERE user_id=u.id AND role='staff') AND EXISTS(SELECT 1 FROM support_agents WHERE user_id=u.id))))`, actor).Scan(&desk); err != nil {
			return err
		}
		if !desk {
			return ErrForbidden
		}
	}
	var status string
	if err = tx.QueryRow(ctx, `SELECT status FROM ta_schedule_change_requests WHERE id=$1 FOR UPDATE`, r.ID).Scan(&status); err != nil {
		return err
	}
	if status != "pending" {
		return Conflict("คำร้องนี้ได้รับการดำเนินการแล้ว")
	}
	if decision == "cancelled" {
		if why, e := scheduleLockedReason(ctx, tx, r.RequesterID, r.TermID); e != nil {
			return e
		} else if why != "" {
			return Conflict(why)
		}
	}
	outcomes := map[uuid.UUID]timetableRecheckOutcome{}
	if decision == "approved" {
		var proof bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM support_attachments WHERE id=$1 AND ticket_id=$2 AND mime='application/pdf' AND message_id IS NOT NULL AND deleted_at IS NULL)`, r.EvidenceID, ticket).Scan(&proof); err != nil {
			return err
		}
		if !proof {
			return Conflict("หลักฐาน PDF ของคำร้องไม่พร้อมใช้งาน ไม่สามารถยืนยันแก้ไขข้อมูลได้")
		}
		if issued, e := termAppointmentIssued(ctx, tx, r.RequesterID, r.TermID); e != nil {
			return e
		} else if !issued {
			return Conflict("ไม่พบใบแต่งตั้งสำหรับคำร้องนี้ กรุณาปฏิเสธคำร้อง")
		}
		if _, err = tx.Exec(ctx, `SELECT set_config('tapay.schedule_correction_actor',$1,true),set_config('tapay.schedule_correction_request',$2,true)`, actor.String(), r.ID.String()); err != nil {
			return err
		}
		all, e := loadChangeClasses(ctx, tx, r.RequesterID, r.TermID)
		if e != nil {
			return e
		}
		current := selectChangeCourse(all, r.CourseCode)
		if !reflect.DeepEqual(current, r.Original) {
			return Conflict("ตารางเรียนวิชานี้เปลี่ยนหลังยื่นคำร้อง กรุณาปฏิเสธคำร้องและให้ TA ยื่นใหม่")
		}
		combined := []ClassBlock{}
		for _, b := range all {
			if b.CourseCode != r.CourseCode {
				combined = append(combined, b)
			}
		}
		combined = append(combined, r.Proposed...)
		if err = assertNoOverlappingOwnClasses(combined); err != nil {
			return err
		}
		if r.Action == "delete" {
			_, err = tx.Exec(ctx, `DELETE FROM ta_class_schedules WHERE user_id=$1 AND term_id=$2 AND course_code=$3`, r.RequesterID, r.TermID, r.CourseCode)
		} else {
			for _, b := range r.Proposed {
				_, err = tx.Exec(ctx, `UPDATE ta_class_schedules SET day_of_week=$1,start_time=$2::time,end_time=$3::time,sec_no=NULLIF($4,'') WHERE id=$5::uuid AND user_id=$6 AND term_id=$7 AND course_code=$8`, b.DayOfWeek, b.StartTime, b.EndTime, b.SecNo, b.ID, r.RequesterID, r.TermID, r.CourseCode)
				if err != nil {
					return err
				}
			}
		}
		if err != nil {
			return err
		}
		// An evidence-backed removal of the last class is a complete timetable.
		// Make the approved proof visible to checks in this same transaction.
		if _, err = tx.Exec(ctx, `UPDATE ta_schedule_change_requests SET status='approved',decided_by=$2,decided_at=now() WHERE id=$1`, r.ID, actor); err != nil {
			return err
		}
		if s.requests != nil {
			rows, e := tx.Query(ctx, `SELECT DISTINCT r.id FROM ta_requests r JOIN ta_request_assignments a ON a.request_id=r.id JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE a.ta_id=$1 AND tc.term_id=$2 AND (r.status='approved' OR (r.status='rejected' AND r.decided_by IS NULL)) ORDER BY r.id`, r.RequesterID, r.TermID)
			if e != nil {
				return e
			}
			ids := []uuid.UUID{}
			for rows.Next() {
				var id uuid.UUID
				if e = rows.Scan(&id); e != nil {
					rows.Close()
					return e
				}
				ids = append(ids, id)
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return e
			}
			for _, id := range ids {
				o, e := s.requests.recheckApprovedTx(ctx, tx, id, r.RequesterID)
				if e != nil {
					return e
				}
				outcomes[id] = o
			}
		}
	}
	if _, err = tx.Exec(ctx, `UPDATE ta_schedule_change_requests SET status=$2,decision_reason=$3,decided_by=$4,decided_at=now() WHERE id=$1`, r.ID, decision, reason, actor); err != nil {
		return err
	}
	var financeFollowup bool
	if decision == "approved" {
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ta_worklog_timetable_reviews h JOIN work_logs w ON w.id=h.worklog_id JOIN ta_request_assignments a ON a.id=w.assignment_id JOIN ta_requests rq ON rq.id=a.request_id JOIN teaching_courses tc ON tc.id=rq.teaching_course_id WHERE a.ta_id=$1 AND tc.term_id=$2 AND h.finance_locked AND h.resolved_at IS NULL)`, r.RequesterID, r.TermID).Scan(&financeFollowup); err != nil {
			return err
		}
	}
	text := "เจ้าหน้าที่อนุมัติคำร้องและปรับตารางเรียนพร้อมคำนวณสถานะและชั่วโมง TA ใหม่แล้ว"
	if decision == "rejected" {
		text = "เจ้าหน้าที่ปฏิเสธคำร้อง\nเหตุผล: " + reason
	}
	if decision == "cancelled" {
		text = "TA ถอนคำร้องแก้ไขตารางเรียนแล้ว"
	}
	if financeFollowup {
		text += "\nพบเวลาที่ผิดเงื่อนไขในเอกสารเบิกจ่ายที่ส่งออกแล้ว ระงับคาบที่มีปัญหาและรอเจ้าหน้าที่จัดการเอกสารเดิม โดยไม่ย้อนยอดการเงินอัตโนมัติ"
	}
	if err = support.RequestDecisionTx(ctx, tx, actor, ticket, text); err != nil {
		return err
	}
	if financeFollowup {
		if _, err = tx.Exec(ctx, `UPDATE support_tickets SET status='working',closed_at=NULL,resolution='' WHERE id=$1`, ticket); err != nil {
			return err
		}
	}
	if err = s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "ta_schedule_change." + decision, Entity: "ta_schedule_change_request", EntityID: r.ID.String(), Before: r, After: map[string]any{"status": decision, "reason": reason, "blocks": r.Proposed, "finance_followup": financeFollowup}}); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	for id, o := range outcomes {
		s.requests.notifyTimetableRecheck(ctx, id, o)
	}
	if decision == "approved" && s.requests != nil {
		return s.requests.ReevaluateForTA(ctx, r.RequesterID, r.TermID)
	}
	return nil
}
