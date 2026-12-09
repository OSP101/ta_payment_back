-- Durable revisions cover every writer, including imports and recovery scripts.
CREATE TABLE ta_timetable_revalidations (
 ta_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 term_id uuid NOT NULL REFERENCES academic_terms(id) ON DELETE CASCADE,
 revision bigint NOT NULL DEFAULT 1,
 checked_revision bigint NOT NULL DEFAULT 0,
 changed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 checked_at timestamptz,
 PRIMARY KEY(ta_id,term_id)
);
CREATE FUNCTION enqueue_ta_timetable_revalidation() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ta uuid; term uuid;
BEGIN
 IF TG_OP='DELETE' THEN ta:=OLD.user_id;term:=OLD.term_id;ELSE ta:=NEW.user_id;term:=NEW.term_id;END IF;
 IF NOT EXISTS(SELECT 1 FROM users WHERE id=ta) OR NOT EXISTS(SELECT 1 FROM academic_terms WHERE id=term) THEN IF TG_OP='DELETE' THEN RETURN OLD;ELSE RETURN NEW;END IF;END IF;
 INSERT INTO ta_timetable_revalidations(ta_id,term_id) VALUES(ta,term)
 ON CONFLICT(ta_id,term_id) DO UPDATE SET revision=ta_timetable_revalidations.revision+1,changed_at=clock_timestamp();
 IF TG_OP='UPDATE' AND (OLD.user_id,OLD.term_id) IS DISTINCT FROM (NEW.user_id,NEW.term_id) THEN
  INSERT INTO ta_timetable_revalidations(ta_id,term_id) VALUES(OLD.user_id,OLD.term_id)
  ON CONFLICT(ta_id,term_id) DO UPDATE SET revision=ta_timetable_revalidations.revision+1,changed_at=clock_timestamp();
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD;ELSE RETURN NEW;END IF;
END $$;
CREATE TRIGGER ta_timetable_enqueue AFTER INSERT OR UPDATE OR DELETE ON ta_class_schedules FOR EACH ROW EXECUTE FUNCTION enqueue_ta_timetable_revalidation();
CREATE TABLE ta_worklog_timetable_reviews (
 worklog_id uuid PRIMARY KEY REFERENCES work_logs(id) ON DELETE CASCADE,
 reason text NOT NULL,
 detected_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 last_checked_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 resolved_at timestamptz,
 finance_locked boolean NOT NULL DEFAULT false
);

-- The same predicate guards new submissions/approvals and retrospective review.
CREATE FUNCTION ta_worklog_timetable_violation(asg uuid,day date,starts time,ends time,act text) RETURNS text LANGUAGE sql STABLE AS $$
 SELECT CASE
 WHEN r.status<>'approved' THEN 'คำขอ TA ของรายวิชานี้ไม่ผ่านการอนุมัติหลังตรวจสอบตารางเรียนใหม่'
 WHEN a.state='dropped' THEN 'ไม่สามารถปฏิบัติงานในกลุ่มเรียนนี้ได้หลังตรวจสอบตารางเรียนใหม่'
 WHEN EXISTS(SELECT 1 FROM ta_schedule_resubmissions z WHERE z.user_id=a.ta_id AND z.term_id=tc.term_id AND z.submitted_at IS NULL) THEN 'ตารางเรียนใหม่ยังไม่ได้รับการยืนยัน'
 WHEN NOT EXISTS(SELECT 1 FROM users u WHERE u.id=a.ta_id AND u.study_level IN ('master','phd')) AND EXISTS(SELECT 1 FROM ta_class_schedules cs WHERE cs.user_id=a.ta_id AND cs.term_id=tc.term_id AND NOT cs.is_wba AND cs.day_of_week=EXTRACT(DOW FROM day)::int AND cs.start_time<ends AND starts<cs.end_time) THEN 'ช่วงเวลาปฏิบัติงานตรงกับตารางเรียนของ TA ที่ตรวจสอบใหม่'
 WHEN act IN ('lecture','lab') AND EXISTS(SELECT 1 FROM ta_assignment_session_exclusions e JOIN section_schedules ss ON ss.id=e.schedule_id WHERE e.assignment_id=a.id AND ss.kind=act AND ss.day_of_week=EXTRACT(DOW FROM day)::int AND ss.start_time<ends AND starts<ss.end_time) THEN 'คาบสอนนี้ถูกตัดออกเนื่องจากเวลาชนกับรายวิชาอื่น'
 WHEN act='lecture' AND COALESCE(w.attendance_hrs,0)+COALESCE(w.help_teach_hrs,0)<=0 THEN 'ไม่มีภาระงานบรรยายที่ได้รับอนุมัติหลังตรวจสอบตารางเรียนใหม่'
 WHEN act='lab' AND COALESCE(w.lab_hrs,0)+COALESCE(w.help_teach_hrs,0)<=0 THEN 'ไม่มีภาระงานปฏิบัติการที่ได้รับอนุมัติหลังตรวจสอบตารางเรียนใหม่'
 ELSE '' END
 FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id LEFT JOIN ta_workload_forms w ON w.assignment_id=a.id WHERE a.id=asg
$$;

CREATE FUNCTION guard_timetable_worklog_eligibility() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ta uuid;term uuid;why text;
BEGIN
 IF NEW.status NOT IN ('submitted','approved') THEN RETURN NEW;END IF;
 SELECT a.ta_id,tc.term_id INTO ta,term FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE a.id=NEW.assignment_id;
 PERFORM pg_advisory_xact_lock(hashtextextended(ta::text||'/'||term::text,177));
 why:=ta_worklog_timetable_violation(NEW.assignment_id,NEW.work_date,NEW.start_time,NEW.end_time,NEW.activity);
 IF COALESCE(why,'')<>'' THEN RAISE EXCEPTION '%',why USING ERRCODE='P0001';END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER worklog_timetable_eligibility BEFORE INSERT OR UPDATE ON work_logs FOR EACH ROW EXECUTE FUNCTION guard_timetable_worklog_eligibility();

-- A rejected row must remain returnable even when its parent was invalidated.
-- Submission/approval still requires a confirmed timetable and approval.
CREATE OR REPLACE FUNCTION ta_timetable_progress_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE ta uuid; term uuid; asg uuid; sent timestamptz;
BEGIN
 IF TG_TABLE_NAME='work_logs' THEN
  IF TG_OP='DELETE' THEN
   IF OLD.status='draft' AND OLD.submitted_at IS NULL AND OLD.approved_at IS NULL THEN RETURN OLD; END IF;
   asg:=OLD.assignment_id;sent:=COALESCE(OLD.submitted_at,OLD.approved_at,now());
  ELSE
   IF NEW.status='draft' AND NEW.submitted_at IS NULL AND NEW.approved_at IS NULL THEN RETURN NEW; END IF;
   asg:=NEW.assignment_id;sent:=COALESCE(NEW.submitted_at,NEW.approved_at,now());
  END IF;
  SELECT a.ta_id,tc.term_id INTO ta,term FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE a.id=asg;
  IF ta IS NULL THEN IF TG_OP='DELETE' THEN RETURN OLD; ELSE RETURN NEW; END IF; END IF;
 ELSE
  IF TG_OP='DELETE' THEN ta:=OLD.user_id;term:=OLD.term_id; ELSE ta:=NEW.user_id;term:=NEW.term_id; END IF;
 END IF;
 PERFORM pg_advisory_xact_lock(hashtextextended(ta::text||'/'||term::text,177));
 IF TG_TABLE_NAME='work_logs' THEN
  IF TG_OP<>'DELETE' AND NEW.status IN ('submitted','approved') AND EXISTS(SELECT 1 FROM ta_schedule_resubmissions z WHERE z.user_id=ta AND z.term_id=term AND (z.submitted_at IS NULL OR NOT EXISTS(SELECT 1 FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id WHERE a.id=asg AND r.status='approved'))) THEN
   RAISE EXCEPTION 'Replacement timetable approval is pending' USING ERRCODE='23514',CONSTRAINT='ta_schedule_resubmission_pending';
  END IF;
  INSERT INTO ta_timetable_progress(ta_id,term_id,first_submitted_at) VALUES(ta,term,sent) ON CONFLICT DO NOTHING;
 ELSIF (EXISTS(SELECT 1 FROM ta_timetable_progress p WHERE p.ta_id=ta AND p.term_id=term) OR EXISTS(
  SELECT 1 FROM work_logs w JOIN ta_request_assignments a ON a.id=w.assignment_id JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id
  WHERE a.ta_id=ta AND tc.term_id=term AND (w.status<>'draft' OR w.submitted_at IS NOT NULL OR w.approved_at IS NOT NULL)
 )) AND NOT EXISTS(
 SELECT 1 FROM ta_schedule_change_requests c JOIN users actor ON actor.id::text=current_setting('tapay.schedule_correction_actor',true)
 WHERE c.id::text=current_setting('tapay.schedule_correction_request',true) AND c.requester_id=ta AND c.term_id=term AND c.status='pending'
 AND actor.is_active AND actor.deleted_at IS NULL AND (EXISTS(SELECT 1 FROM user_roles ur WHERE ur.user_id=actor.id AND ur.role='admin') OR (EXISTS(SELECT 1 FROM user_roles ur WHERE ur.user_id=actor.id AND ur.role='staff') AND EXISTS(SELECT 1 FROM support_agents sa WHERE sa.user_id=actor.id)))
 AND EXISTS(SELECT 1 FROM support_attachments proof WHERE proof.id=c.evidence_id AND proof.ticket_id=c.ticket_id AND proof.mime='application/pdf' AND proof.message_id IS NOT NULL AND proof.deleted_at IS NULL)
 ) THEN
  RAISE EXCEPTION 'TA submitted work logs: timetable is locked' USING ERRCODE='23514',CONSTRAINT='ta_timetable_progress_guard';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;


CREATE FUNCTION guard_timetable_finance_transition() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE term uuid;
BEGIN
 IF NEW.status NOT IN ('staff_reviewed','exported','finance_sent') THEN RETURN NEW;END IF;
 IF TG_OP='UPDATE' AND (CASE NEW.status WHEN 'finance_sent' THEN 3 WHEN 'exported' THEN 2 WHEN 'staff_reviewed' THEN 1 ELSE 0 END)<=(CASE OLD.status WHEN 'finance_sent' THEN 3 WHEN 'exported' THEN 2 WHEN 'staff_reviewed' THEN 1 ELSE 0 END) THEN RETURN NEW;END IF;
 SELECT term_id INTO term FROM submission_periods WHERE id=NEW.submission_period_id;
 PERFORM pg_advisory_xact_lock(hashtextextended(NEW.ta_id::text||'/'||term::text,177));
 IF EXISTS(SELECT 1 FROM work_logs w JOIN ta_request_assignments a ON a.id=w.assignment_id JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id JOIN academic_terms trm ON trm.id=tc.term_id JOIN submission_periods sp ON sp.id=NEW.submission_period_id AND sp.term_id=tc.term_id AND sp.year_month=trm.academic_year::text||'-'||to_char(w.work_date,'MM')
 WHERE a.ta_id=NEW.ta_id AND tc.id=NEW.teaching_course_id AND ((w.status IN ('submitted','approved') AND COALESCE(ta_worklog_timetable_violation(w.assignment_id,w.work_date,w.start_time,w.end_time,w.activity),'')<>'') OR EXISTS(SELECT 1 FROM ta_worklog_timetable_reviews h WHERE h.worklog_id=w.id AND h.resolved_at IS NULL))) THEN
  RAISE EXCEPTION 'พบรายการเวลาที่ผิดเงื่อนไขหลังตรวจตารางเรียนใหม่ ต้องตรวจสอบและแก้ไขก่อนส่งต่อการเบิกจ่าย' USING ERRCODE='P0001';
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER submission_timetable_review_guard BEFORE INSERT OR UPDATE ON submission_period_status FOR EACH ROW EXECUTE FUNCTION guard_timetable_finance_transition();

CREATE FUNCTION resolve_timetable_worklog_review() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF COALESCE(ta_worklog_timetable_violation(NEW.assignment_id,NEW.work_date,NEW.start_time,NEW.end_time,NEW.activity),'')='' THEN
  UPDATE ta_worklog_timetable_reviews SET resolved_at=clock_timestamp(),last_checked_at=clock_timestamp() WHERE worklog_id=NEW.id AND resolved_at IS NULL;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER worklog_timetable_review_resolved AFTER INSERT OR UPDATE ON work_logs FOR EACH ROW EXECUTE FUNCTION resolve_timetable_worklog_review();

-- Explicit staff reversals reopen review; queued checks then return rows that
-- were previously frozen in a finance/exported month.
CREATE FUNCTION enqueue_reopened_timetable_review() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE term uuid;
BEGIN
 IF OLD.status IN ('exported','finance_sent') AND NEW.status NOT IN ('exported','finance_sent') THEN
  SELECT term_id INTO term FROM submission_periods WHERE id=NEW.submission_period_id;
  IF term IS NOT NULL THEN
   INSERT INTO ta_timetable_revalidations(ta_id,term_id) VALUES(NEW.ta_id,term)
   ON CONFLICT(ta_id,term_id) DO UPDATE SET revision=ta_timetable_revalidations.revision+1,changed_at=clock_timestamp();
  END IF;
 END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER submission_timetable_reopened AFTER UPDATE ON submission_period_status FOR EACH ROW EXECUTE FUNCTION enqueue_reopened_timetable_review();
