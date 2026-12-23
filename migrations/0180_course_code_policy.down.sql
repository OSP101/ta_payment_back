DROP TRIGGER section_course_code_policy ON sections;
DROP TRIGGER teaching_course_code_policy ON teaching_courses;
DROP FUNCTION guard_course_code_policy();
DROP FUNCTION course_code_matches_policy(text,jsonb);
DROP TABLE course_code_policy_history;
DROP TABLE course_code_policy;
