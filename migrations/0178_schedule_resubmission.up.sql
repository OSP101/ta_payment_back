CREATE TABLE ta_schedule_resubmissions (
 user_id uuid NOT NULL REFERENCES users(id) ON DELETE CASCADE,
 term_id uuid NOT NULL REFERENCES academic_terms(id) ON DELETE CASCADE,
 reset_id uuid NOT NULL DEFAULT gen_random_uuid(),
 reset_at timestamptz NOT NULL,
 reset_by uuid REFERENCES users(id),
 submitted_at timestamptz,
 PRIMARY KEY(user_id,term_id)
);

CREATE OR REPLACE FUNCTION ta_has_class_schedule(ta uuid,term uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
 SELECT NOT EXISTS(SELECT 1 FROM ta_schedule_resubmissions WHERE user_id=ta AND term_id=term AND submitted_at IS NULL)
 AND (EXISTS(SELECT 1 FROM ta_class_schedules WHERE user_id=ta AND term_id=term)
 OR EXISTS(SELECT 1 FROM ta_schedule_change_requests WHERE requester_id=ta AND term_id=term AND status='approved' AND action='delete' AND proposed_blocks='[]'::jsonb))
$$;

-- Reset keeps appointment documents and draft work intact, but removes the
-- live approval until the TA explicitly submits a complete replacement.
CREATE FUNCTION ta_wait_for_replacement_schedule(ta uuid,term uuid,actor uuid,why text,reset_time timestamptz DEFAULT clock_timestamp()) RETURNS uuid LANGUAGE plpgsql AS $$
DECLARE ids uuid[]; people uuid[]; person uuid; rid uuid; token uuid; rec record;
BEGIN
 PERFORM pg_advisory_xact_lock(hashtextextended(term::text,175));
 SELECT COALESCE(array_agg(DISTINCT r.id ORDER BY r.id),'{}'::uuid[]) INTO ids
 FROM ta_requests r JOIN teaching_courses tc ON tc.id=r.teaching_course_id JOIN ta_request_assignments a ON a.request_id=r.id
 WHERE a.ta_id=ta AND tc.term_id=term AND (r.status IN ('approved','submitted') OR (r.status='rejected' AND r.decided_by IS NULL AND r.reject_reason IN ('ผู้ช่วยสอนติดตารางเรียนทุกคาบในทุกกลุ่มที่ขอ จึงช่วยสอนไม่ได้','ผู้ช่วยสอนทุกคนในคำขอนี้ติดตารางเรียนทุกคาบ จึงไม่มีใครสอนได้')));
 SELECT array_agg(DISTINCT x ORDER BY x) INTO people FROM (SELECT ta AS x UNION SELECT ta_id FROM ta_request_assignments WHERE request_id=ANY(ids)) q;
 FOREACH person IN ARRAY people LOOP
  PERFORM pg_advisory_xact_lock(hashtextextended(person::text||'/'||term::text,177));
 END LOOP;
 PERFORM pg_advisory_xact_lock(hashtextextended('ta_class_schedules/'||ta::text||'/'||term::text,7));
 IF EXISTS(SELECT 1 FROM ta_class_schedules WHERE user_id=ta AND term_id=term) THEN
  RAISE EXCEPTION 'Timetable must be reset before approval withdrawal' USING ERRCODE='23514';
 END IF;
 IF EXISTS(SELECT 1 FROM ta_timetable_progress WHERE ta_id=ANY(people) AND term_id=term)
 OR EXISTS(SELECT 1 FROM work_logs w JOIN ta_request_assignments a ON a.id=w.assignment_id JOIN ta_requests r ON r.id=a.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE a.ta_id=ANY(people) AND tc.term_id=term AND (w.status<>'draft' OR w.submitted_at IS NOT NULL OR w.approved_at IS NOT NULL))
 OR EXISTS(SELECT 1 FROM submission_period_status st JOIN submission_periods sp ON sp.id=st.submission_period_id WHERE st.ta_id=ANY(people) AND sp.term_id=term AND st.status IN ('exported','finance_sent'))
 OR EXISTS(SELECT 1 FROM grad_lump_ledger g JOIN teaching_courses tc ON tc.id=g.teaching_course_id WHERE g.ta_id=ANY(people) AND tc.term_id=term) THEN
  RAISE EXCEPTION 'Submitted work or payout history prevents timetable reset' USING ERRCODE='23514';
 END IF;
 FOREACH rid IN ARRAY ids LOOP
  INSERT INTO ta_request_calculation_snapshots(request_id,actor_id,event,inputs)
  SELECT r.id,COALESCE(actor,'00000000-0000-0000-0000-000000000000'::uuid),'before_schedule_reset',jsonb_build_object('schema_version',1,'request',to_jsonb(r),'sections',COALESCE((SELECT jsonb_agg(jsonb_build_object('assignment',to_jsonb(a),'workload',to_jsonb(w))) FROM ta_request_assignments a LEFT JOIN ta_workload_forms w ON w.assignment_id=a.id WHERE a.request_id=r.id),'[]'::jsonb)) FROM ta_requests r WHERE r.id=rid;
 END LOOP;
 UPDATE ta_workload_forms w SET attendance_hrs=GREATEST(w.attendance_hrs,COALESCE((a.pre_clash->>'attendance_hrs')::numeric,0)),lab_hrs=GREATEST(w.lab_hrs,COALESCE((a.pre_clash->>'lab_hrs')::numeric,0))
 FROM ta_request_assignments a WHERE a.id=w.assignment_id AND a.ta_id=ta AND a.request_id=ANY(ids) AND a.pre_clash IS NOT NULL;
 DELETE FROM ta_assignment_session_exclusions e USING ta_request_assignments a WHERE e.assignment_id=a.id AND a.ta_id=ta AND a.request_id=ANY(ids);
 UPDATE ta_request_assignments SET state='active',state_reason=NULL,state_decided_at=NULL,pre_clash=NULL
 WHERE ta_id=ta AND request_id=ANY(ids) AND (state<>'dropped' OR pre_clash IS NOT NULL);
 UPDATE ta_requests SET status='submitted',decided_at=NULL,decided_by=NULL,reject_reason=NULL,decision_checks='[]'::jsonb,lecturer_notified_at=NULL,lecturer_note=NULL,updated_at=clock_timestamp() WHERE id=ANY(ids);
 INSERT INTO ta_schedule_resubmissions(user_id,term_id,reset_at,reset_by) VALUES(ta,term,reset_time,actor)
 ON CONFLICT(user_id,term_id) DO UPDATE SET reset_id=gen_random_uuid(),reset_at=EXCLUDED.reset_at,reset_by=EXCLUDED.reset_by,submitted_at=NULL
 RETURNING reset_id INTO token;
 FOREACH rid IN ARRAY ids LOOP
  INSERT INTO ta_request_calculation_snapshots(request_id,actor_id,event,inputs)
  SELECT r.id,COALESCE(actor,'00000000-0000-0000-0000-000000000000'::uuid),'awaiting_replacement_schedule',jsonb_build_object('schema_version',1,'request',to_jsonb(r),'reset_id',token,'term_id',term) FROM ta_requests r WHERE r.id=rid;
 END LOOP;
 INSERT INTO audit_logs(actor_id,action,entity,entity_id,note,"after") VALUES(actor,'ta_schedule.awaiting_resubmission','user',ta::text,why,jsonb_build_object('term_id',term,'reset_id',token,'request_ids',ids));
 INSERT INTO notifications(id,user_id,channel,title,body,link) VALUES(gen_random_uuid(),ta,'in_app','กรุณากรอกและยืนยันตารางเรียนใหม่','ตารางเรียนถูกรีเซ็ต คำขอ TA กลับเป็นรออนุมัติ กรุณากรอกตารางให้ครบแล้วกดยืนยันเพื่อให้ระบบพิจารณาใหม่','/ta/schedule?term_id='||term::text);
 FOR rec IN SELECT DISTINCT lecturer_id,teaching_course_id FROM ta_requests WHERE id=ANY(ids) LOOP
  INSERT INTO notifications(id,user_id,channel,title,body,link) VALUES(gen_random_uuid(),rec.lecturer_id,'in_app','คำขอ TA กลับเป็นรออนุมัติหลังรีเซ็ตตารางเรียน','ระบบจะพิจารณาคำขอใหม่เมื่อ TA กรอกและยืนยันตารางเรียนครบแล้ว','/lecturer/courses/'||rec.teaching_course_id::text||'/request');
 END LOOP;
 RETURN token;
END $$;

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

-- Recover legacy staff resets that left an approval attached to an empty
-- timetable. Never touch a student/legacy co-TA whose work has progressed.
DO $$ DECLARE rec record; BEGIN
 FOR rec IN
  SELECT DISTINCT ON (u.id,t.id) u.id AS ta,t.id AS term,a.actor_id,a.at
  FROM audit_logs a JOIN users u ON u.id::text=a.entity_id JOIN academic_terms t ON t.id::text=a."after"->>'term_id'
  WHERE a.action='ta_data.reset' AND a."after"->>'schedule'='true'
   AND NOT EXISTS(SELECT 1 FROM ta_class_schedules cs WHERE cs.user_id=u.id AND cs.term_id=t.id)
   AND NOT EXISTS(SELECT 1 FROM ta_schedule_resubmissions x WHERE x.user_id=u.id AND x.term_id=t.id)
   AND NOT EXISTS(SELECT 1 FROM ta_timetable_progress p WHERE p.ta_id=u.id AND p.term_id=t.id)
   AND EXISTS(SELECT 1 FROM ta_request_assignments x JOIN ta_requests r ON r.id=x.request_id JOIN teaching_courses tc ON tc.id=r.teaching_course_id WHERE x.ta_id=u.id AND tc.term_id=t.id AND r.status='approved')
  ORDER BY u.id,t.id,a.at DESC
 LOOP
  BEGIN
   PERFORM ta_wait_for_replacement_schedule(rec.ta,rec.term,rec.actor_id,'กู้สถานะรออนุมัติจากการรีเซ็ตตารางเรียนก่อนปรับระบบ',rec.at);
  EXCEPTION WHEN check_violation THEN
   RAISE NOTICE 'Skipped a legacy reset with progressed work or payout history';
  END;
 END LOOP;
END $$;
