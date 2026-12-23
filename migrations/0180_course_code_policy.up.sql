CREATE TABLE course_code_policy (
 id boolean PRIMARY KEY DEFAULT true CHECK(id),
 version bigint NOT NULL DEFAULT 1 CHECK(version>0),
 rules jsonb NOT NULL CHECK(jsonb_typeof(rules)='array' AND jsonb_array_length(rules) BETWEEN 1 AND 50),
 updated_at timestamptz NOT NULL DEFAULT clock_timestamp(),
 updated_by_name text NOT NULL DEFAULT 'ระบบ'
);
INSERT INTO course_code_policy(rules) VALUES ('[
 {"id":"00000000-0000-4000-8000-000000000001","name":"รหัสเดิม 6 หลัก","kind":"digits","prefix":"","letters":0,"digits":6},
 {"id":"00000000-0000-4000-8000-000000000002","name":"ตัวอักษรใหญ่ 2 ตัวและตัวเลข 6 หลัก","kind":"letters","prefix":"","letters":2,"digits":6}
]');
CREATE TABLE course_code_policy_history (
 version bigint PRIMARY KEY, rules jsonb NOT NULL, reason text NOT NULL,
 actor_name text NOT NULL, at timestamptz NOT NULL DEFAULT clock_timestamp()
);
INSERT INTO course_code_policy_history(version,rules,reason,actor_name)
 SELECT version,rules,'ค่าเริ่มต้น รองรับรูปแบบเดิม','ระบบ' FROM course_code_policy;
-- Bounded character comparisons, not administrator-supplied regular expressions.
CREATE FUNCTION course_code_matches_policy(code text,rules jsonb) RETURNS boolean LANGUAGE sql IMMUTABLE AS $$
 SELECT COALESCE(bool_or(
 CASE r->>'kind'
 WHEN 'digits' THEN length(code)=(r->>'digits')::int AND code ~ '^[0-9]+$'
 WHEN 'prefix' THEN length(code)=length(r->>'prefix')+(r->>'digits')::int AND left(code,length(r->>'prefix'))=r->>'prefix' AND right(code,(r->>'digits')::int) ~ '^[0-9]+$'
 WHEN 'letters' THEN length(code)=(r->>'letters')::int+(r->>'digits')::int AND left(code,(r->>'letters')::int) ~ '^[A-Z]+$' AND right(code,(r->>'digits')::int) ~ '^[0-9]+$'
 ELSE false END),false) FROM jsonb_array_elements(rules) r
$$;
-- Share-lock the same singleton the policy editor updates. A concurrent course
-- write either uses the previous policy before the edit, or validates the new one.
CREATE FUNCTION guard_course_code_policy() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE rules jsonb; codes text[]; code text;
BEGIN
 SELECT p.rules INTO STRICT rules FROM course_code_policy p WHERE id FOR SHARE;
 IF TG_TABLE_NAME='teaching_courses' THEN
  codes:=ARRAY[NEW.code]||COALESCE(NEW.alt_codes,'{}'::text[]);
 ELSE
  codes:=CASE WHEN NEW.course_code IS NULL THEN '{}'::text[] ELSE ARRAY[NEW.course_code] END;
 END IF;
 FOREACH code IN ARRAY codes LOOP
  IF NOT course_code_matches_policy(code,rules) THEN
   RAISE EXCEPTION 'รหัสวิชาไม่ตรงกับเงื่อนไขปัจจุบัน กรุณาโหลดเงื่อนไขใหม่' USING ERRCODE='P0001';
  END IF;
 END LOOP;
 RETURN NEW;
END $$;
CREATE TRIGGER teaching_course_code_policy BEFORE INSERT OR UPDATE OF code,alt_codes ON teaching_courses FOR EACH ROW EXECUTE FUNCTION guard_course_code_policy();
CREATE TRIGGER section_course_code_policy BEFORE INSERT OR UPDATE OF course_code ON sections FOR EACH ROW EXECUTE FUNCTION guard_course_code_policy();
