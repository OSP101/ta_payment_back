DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM ta_schedule_resubmissions) THEN RAISE EXCEPTION 'Cannot remove timetable resubmission history'; END IF;
END $$;
DROP FUNCTION ta_wait_for_replacement_schedule(uuid,uuid,uuid,text,timestamptz);
CREATE OR REPLACE FUNCTION ta_has_class_schedule(ta uuid,term uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM ta_class_schedules WHERE user_id=ta AND term_id=term)
 OR EXISTS(SELECT 1 FROM ta_schedule_change_requests WHERE requester_id=ta AND term_id=term AND status='approved' AND action='delete' AND proposed_blocks='[]'::jsonb)
$$;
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

DROP TABLE ta_schedule_resubmissions;
