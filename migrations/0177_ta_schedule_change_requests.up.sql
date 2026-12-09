CREATE TABLE ta_schedule_change_requests (
 id uuid PRIMARY KEY,
 requester_id uuid NOT NULL REFERENCES users(id),
 term_id uuid NOT NULL REFERENCES academic_terms(id),
 ticket_id uuid NOT NULL UNIQUE REFERENCES support_tickets(id),
 course_code text NOT NULL,
 action text NOT NULL CHECK(action IN ('edit','delete')),
 reason text NOT NULL CHECK(char_length(reason) BETWEEN 1 AND 2000),
 original_blocks jsonb NOT NULL,
 proposed_blocks jsonb NOT NULL,
 evidence_id uuid NOT NULL REFERENCES support_attachments(id),
 evidence_sha256 text NOT NULL,
 status text NOT NULL DEFAULT 'pending' CHECK(status IN ('pending','approved','rejected','cancelled')),
 decision_reason text NOT NULL DEFAULT '',
 decided_by uuid REFERENCES users(id),
 created_at timestamptz NOT NULL DEFAULT now(),
 decided_at timestamptz,
 CHECK(status <> 'rejected' OR char_length(decision_reason)>0)
);
CREATE UNIQUE INDEX ta_schedule_change_pending ON ta_schedule_change_requests(requester_id,term_id,course_code) WHERE status='pending';
CREATE INDEX ta_schedule_change_history ON ta_schedule_change_requests(requester_id,term_id,created_at DESC);

-- A timetable emptied by an evidence-backed approved removal is complete,
-- rather than a missing submission. Do not invent a WBA class for the student.
CREATE FUNCTION ta_has_class_schedule(ta uuid,term uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT EXISTS(SELECT 1 FROM ta_class_schedules WHERE user_id=ta AND term_id=term)
 OR EXISTS(SELECT 1 FROM ta_schedule_change_requests WHERE requester_id=ta AND term_id=term AND status='approved' AND action='delete' AND proposed_blocks='[]'::jsonb)
$$;

CREATE TABLE ta_timetable_progress (
 ta_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 term_id uuid NOT NULL REFERENCES academic_terms(id) ON DELETE CASCADE,
 first_submitted_at timestamptz NOT NULL,
 PRIMARY KEY(ta_id,term_id)
);
INSERT INTO ta_timetable_progress(ta_id,term_id,first_submitted_at)
 SELECT a.ta_id,tc.term_id,MIN(COALESCE(w.submitted_at,w.approved_at,now()))
 FROM work_logs w JOIN ta_request_assignments a ON a.id=w.assignment_id JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id
 WHERE w.status<>'draft' OR w.submitted_at IS NOT NULL OR w.approved_at IS NOT NULL
 GROUP BY a.ta_id,tc.term_id;

-- Serialize first submission/approval with timetable mutations, including
-- legacy staff reset/edit paths. Preserve the milestone after log deletion.
CREATE FUNCTION ta_timetable_progress_guard() RETURNS trigger LANGUAGE plpgsql AS $$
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
CREATE TRIGGER ta_timetable_progress_guard BEFORE INSERT OR UPDATE OR DELETE ON ta_class_schedules FOR EACH ROW EXECUTE FUNCTION ta_timetable_progress_guard();
CREATE TRIGGER ta_worklog_progress_guard BEFORE INSERT OR UPDATE OR DELETE ON work_logs FOR EACH ROW EXECUTE FUNCTION ta_timetable_progress_guard();
