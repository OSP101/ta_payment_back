DO $$ BEGIN IF EXISTS(SELECT 1 FROM ta_worklog_timetable_reviews) THEN RAISE EXCEPTION 'Cannot discard retrospective timetable review history'; END IF; END $$;
DROP TRIGGER submission_timetable_reopened ON submission_period_status;
DROP FUNCTION enqueue_reopened_timetable_review();
DROP TRIGGER submission_timetable_review_guard ON submission_period_status;
DROP FUNCTION guard_timetable_finance_transition();
DROP TRIGGER worklog_timetable_review_resolved ON work_logs;
DROP FUNCTION resolve_timetable_worklog_review();
DROP TRIGGER worklog_timetable_eligibility ON work_logs;
DROP FUNCTION guard_timetable_worklog_eligibility();
DROP FUNCTION ta_worklog_timetable_violation(uuid,date,time,time,text);
DROP TRIGGER ta_timetable_enqueue ON ta_class_schedules;
DROP FUNCTION enqueue_ta_timetable_revalidation();
DROP TABLE ta_worklog_timetable_reviews;
DROP TABLE ta_timetable_revalidations;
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
  IF TG_OP<>'DELETE' AND EXISTS(SELECT 1 FROM ta_schedule_resubmissions z WHERE z.user_id=ta AND z.term_id=term AND (z.submitted_at IS NULL OR NOT EXISTS(SELECT 1 FROM ta_request_assignments a JOIN ta_requests r ON r.id=a.request_id WHERE a.id=asg AND r.status='approved'))) THEN
   RAISE EXCEPTION 'Replacement timetable approval is pending' USING ERRCODE='23514',CONSTRAINT='ta_schedule_resubmission_pending';
  END IF;
  INSERT INTO ta_timetable_progress(ta_id,term_id,first_submitted_at) VALUES(ta,term,sent) ON CONFLICT DO NOTHING;
 ELSIF EXISTS(SELECT 1 FROM ta_timetable_progress p WHERE p.ta_id=ta AND p.term_id=term) OR EXISTS(
  SELECT 1 FROM work_logs w JOIN ta_request_assignments a ON a.id=w.assignment_id JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id
  WHERE a.ta_id=ta AND tc.term_id=term AND (w.status<>'draft' OR w.submitted_at IS NOT NULL OR w.approved_at IS NOT NULL)
 ) THEN
  RAISE EXCEPTION 'TA submitted work logs: timetable is locked' USING ERRCODE='23514',CONSTRAINT='ta_timetable_progress_guard';
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END $$;

