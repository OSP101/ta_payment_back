DO $$ BEGIN
 IF EXISTS(SELECT 1 FROM ta_schedule_change_requests) OR EXISTS(SELECT 1 FROM ta_timetable_progress) THEN
  RAISE EXCEPTION 'Cannot remove timetable correction or submission history';
 END IF;
END $$;
DROP TRIGGER ta_worklog_progress_guard ON work_logs;
DROP TRIGGER ta_timetable_progress_guard ON ta_class_schedules;
DROP FUNCTION ta_timetable_progress_guard();
DROP FUNCTION ta_has_class_schedule(uuid,uuid);
DROP TABLE ta_schedule_change_requests;
DROP TABLE ta_timetable_progress;
