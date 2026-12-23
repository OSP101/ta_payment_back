package service

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"
)

func codeRule(kind, prefix string, letters, digits int) CourseCodeRule {
	return CourseCodeRule{ID: uuid.NewString(), Name: "Test " + kind, Kind: kind, Prefix: prefix, Letters: letters, Digits: digits}
}
func TestCourseCodePolicyMatcher(t *testing.T) {
	rules := append(defaultCourseCodeRules(), codeRule("prefix", "ABC", 0, 7))
	for _, c := range []struct {
		code string
		ok   bool
	}{{"CC363001", true}, {"CP353201", true}, {"342233", true}, {"ABC1234567", true}, {"abc1234567", false}, {"ABC123456", false}, {"ABC12345678", false}, {"CC๓๖๓๐๐๑", false}, {"CC363001/", false}, {"", false}, {"X1", false}} {
		t.Run(c.code, func(t *testing.T) {
			if courseCodeMatches(c.code, rules) != c.ok {
				t.Fatalf("code %q", c.code)
			}
		})
	}
	for _, r := range []CourseCodeRule{codeRule("prefix", ".*", 0, 6), codeRule("letters", "", 9, 6), codeRule("digits", "", 0, 0), codeRule("digits", "", 0, 13), codeRule("unknown", "", 0, 6), codeRule("prefix", "CC", 1, 6)} {
		if normalizeCourseCodeRules([]CourseCodeRule{r}) == nil {
			t.Fatalf("invalid rule accepted: %+v", r)
		}
	}
	if normalizeCourseCodeRules(nil) == nil {
		t.Fatal("last rule removed")
	}
	r := codeRule("prefix", "cc", 0, 6)
	if err := normalizeCourseCodeRules([]CourseCodeRule{r}); err != nil {
		t.Fatal(err)
	}
	dup := []CourseCodeRule{codeRule("digits", "", 0, 6), codeRule("digits", "", 0, 6)}
	if normalizeCourseCodeRules(dup) == nil {
		t.Fatal("duplicate format")
	}
}
func TestCourseCodePolicyCRUDHistoryAndRollback(t *testing.T) {
	f := newFixture(t, fixtureOpts{NoRequest: true})
	s := newTeachingSvc(t, f)
	p, e := s.CourseCodePolicy(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	rule := codeRule("prefix", "ABC", 0, 7)
	rules := append(p.Rules, rule)
	if _, e = s.UpdateCourseCodePolicy(f.ctx, f.TAID, CourseCodePolicyUpdate{p.Version, rules, "เพิ่มรูปแบบใหม่"}); e == nil {
		t.Fatal("TA changed rules")
	}
	p, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, rules, "เพิ่มรูปแบบใหม่"})
	if e != nil {
		t.Fatal(e)
	}
	if p.Version != 2 || !courseCodeMatches("ABC1234567", p.Rules) {
		t.Fatal("new rule not active")
	}
	if _, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{1, rules, "แก้ไขจากข้อมูลเก่า"}); e == nil {
		t.Fatal("stale edit")
	}
	edited := append([]CourseCodeRule{}, p.Rules...)
	edited[2].Digits = 8
	p, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, edited, "เปลี่ยนความยาวรหัส"})
	if e != nil {
		t.Fatal(e)
	}
	if !courseCodeMatches("ABC12345678", p.Rules) || courseCodeMatches("ABC1234567", p.Rules) {
		t.Fatal("edit not applied")
	}
	p, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, p.Rules[:2], "ลบรูปแบบที่ไม่ใช้"})
	if e != nil {
		t.Fatal(e)
	}
	h, e := s.CourseCodePolicyHistory(f.ctx, 0)
	if e != nil || len(h) != 4 || h[0].Version != 4 || h[0].Reason != "ลบรูปแบบที่ไม่ใช้" || len(h[2].Rules) != 3 {
		t.Fatalf("history: %+v %v", h, e)
	}
	// Existing data must remain accepted; no history/version is created on refusal.
	_, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, []CourseCodeRule{codeRule("digits", "", 0, 6)}, "ลบรูปแบบที่มีใช้งาน"})
	wantRuleErr(t, e, 409, "รหัสวิชาเดิม")
	// Audit, history and policy commit atomically.
	f.exec(`CREATE FUNCTION fail_policy_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.action='course_code_policy.update' THEN RAISE EXCEPTION 'injected audit failure'; END IF; RETURN NEW; END $$; CREATE TRIGGER fail_policy_audit BEFORE INSERT ON audit_logs FOR EACH ROW EXECUTE FUNCTION fail_policy_audit()`)
	_, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, append(p.Rules, codeRule("prefix", "ZZ", 0, 7)), "จำลองบันทึกประวัติล้มเหลว"})
	if e == nil {
		t.Fatal("audit failure was ignored")
	}
	now, _ := s.CourseCodePolicy(f.ctx)
	h, _ = s.CourseCodePolicyHistory(f.ctx, 0)
	if now.Version != p.Version || len(h) != 4 {
		t.Fatal("partial policy/history commit")
	}
}
func TestCourseCodePolicyUsedCodesAndDatabaseGuard(t *testing.T) {
	f := newFixture(t, fixtureOpts{NoRequest: true})
	s := newTeachingSvc(t, f)
	p, _ := s.CourseCodePolicy(f.ctx)
	if _, e := f.Pool.Exec(f.ctx, `UPDATE teaching_courses SET code='ABC1234567' WHERE id=$1`, f.CourseID); e == nil {
		t.Fatal("direct write bypassed policy")
	}
	p, e := s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, append(p.Rules, codeRule("prefix", "ABC", 0, 7)), "เพิ่มรูปแบบรหัสใหม่"})
	if e != nil {
		t.Fatal(e)
	}
	f.exec(`UPDATE teaching_courses SET alt_codes=ARRAY['ABC1234567'] WHERE id=$1`, f.CourseID)
	f.exec(`UPDATE sections SET course_code='ABC1234567' WHERE id=$1`, f.SectionID)
	if _, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, p.Rules[:2], "ลบรูปแบบของรหัสรอง"}); e == nil {
		t.Fatal("orphaned alternate/section code")
	}
	f.exec(`UPDATE teaching_courses SET alt_codes='{}' WHERE id=$1`, f.CourseID)
	if _, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, p.Rules[:2], "ลบรูปแบบของกลุ่มเรียน"}); e == nil {
		t.Fatal("orphaned section code")
	}
	var db bool
	raw, _ := json.Marshal(p.Rules)
	for _, code := range []string{"ABC1234567", "CC363001", "342233", "ABC12345678", "CC๓๖๓๐๐๑", "bad"} {
		if e = f.Pool.QueryRow(f.ctx, `SELECT course_code_matches_policy($1,$2)`, code, raw).Scan(&db); e != nil {
			t.Fatal(e)
		}
		if db != courseCodeMatches(code, p.Rules) {
			t.Fatalf("SQL/Go disagree %q", code)
		}
	}
}
func policyWorkbook(t *testing.T, code string) []byte {
	t.Helper()
	book := excelize.NewFile()
	defer book.Close()
	rows := [][]any{{"CourseCode", "CourseName", "Unit", "Section", "Track", "NumStudents", "Day", "Time", "Kind", "Room"}, {code, "Policy import", "3 (3-0-6)", "1", "regular", 40, "จันทร์", "09:00-12:00", "Lec", "A"}}
	for i, row := range rows {
		axis, _ := excelize.CoordinatesToCellName(1, i+1)
		if e := book.SetSheetRow("Sheet1", axis, &row); e != nil {
			t.Fatal(e)
		}
	}
	b, e := book.WriteToBuffer()
	if e != nil {
		t.Fatal(e)
	}
	return b.Bytes()
}
func TestCourseCodePolicyCreateEditMergeAndImports(t *testing.T) {
	f := newFixture(t, fixtureOpts{NoRequest: true})
	s := newTeachingSvc(t, f)
	p, _ := s.CourseCodePolicy(f.ctx)
	p, e := s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, append(p.Rules, codeRule("prefix", "ABC", 0, 7)), "รองรับรายวิชารูปแบบใหม่"})
	if e != nil {
		t.Fatal(e)
	}
	id, e := s.Create(f.ctx, f.StaffID, CreateTeachingCourseInput{TermID: f.TermID, Code: "abc1234567", NameTH: "Policy test", Credits: 3, LectureHrs: 3, SelfHrs: 6, LecturerIDs: []uuid.UUID{f.LecturerID}, Sections: []CourseSectionInput{{SecNo: "1", Track: "regular", NumStudents: 40}}})
	if e != nil {
		t.Fatal(e)
	}
	code := "ABC1234568"
	if e = s.UpdateCourseInfo(f.ctx, f.StaffID, id, UpdateCourseInfoInput{Code: &code}); e != nil {
		t.Fatal(e)
	}
	if e = s.MergeCourseCode(f.ctx, f.StaffID, id, MergeCodeInput{Code: "ABC1234569"}); e != nil {
		t.Fatal(e)
	}
	body := policyWorkbook(t, "ABC1234570")
	if _, _, _, e = parseNormalizedSheet(body, p.Rules); e != nil {
		t.Fatal(e)
	}
	if _, _, _, e = parseNormalizedSheet(body); e == nil {
		t.Fatal("parser ignored selected policy")
	}
	raw := [][]string{{"ABC1234571", "Raw policy", "3 (3-0-6)"}, {"", "", "", "", "SEC 01", "CP-CS", "40", "จันทร์", "09:00-12:00 Lec A"}}
	if _, _, _, e = parseRawRows(raw, p.Rules); e != nil {
		t.Fatal(e)
	}
	program := programmeRows()
	program[1][1] = "ABC1234572"
	if _, _, _, e = parseNormalizedSheet(programmeBook(t, program, true), p.Rules); e != nil {
		t.Fatal(e)
	}
	review := &REGReview{Courses: []REGCourse{{Code: "ABC1234573", Name: "Policy", Unit: "3 (3-0-6)", Level: "undergrad"}}}
	validateREGReviewWithCodeRules(review, nil, validSectionCurricula, p.Rules)
	for _, issue := range review.Issues {
		if issue.Kind == "code" {
			t.Fatal("review used obsolete format")
		}
	}
	if _, e = s.PreviewImport(f.ctx, f.StaffID, f.TermID, "policy.xlsx", body); e != nil {
		t.Fatal(e)
	}
	// Actual commit path, not just an in-memory preview, also uses the policy.
	_, e = s.CommitImport(f.ctx, f.StaffID, f.TermID, "policy.xlsx", body, nil, nil)
	if e != nil {
		t.Fatal(e)
	}
	var count int
	if e = f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM teaching_courses WHERE term_id=$1 AND code='ABC1234570'`, f.TermID).Scan(&count); e != nil || count != 1 {
		t.Fatalf("import not persisted: %d %v", count, e)
	}
}
func TestCourseCodePolicyConcurrentEditors(t *testing.T) {
	f := newFixture(t, fixtureOpts{NoRequest: true})
	s := newTeachingSvc(t, f)
	p, _ := s.CourseCodePolicy(f.ctx)
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, prefix := range []string{"AAA", "BBB"} {
		wg.Add(1)
		go func(prefix string) {
			defer wg.Done()
			_, e := s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, append(append([]CourseCodeRule{}, p.Rules...), codeRule("prefix", prefix, 0, 7)), "เพิ่มเงื่อนไขพร้อมกัน"})
			results <- e
		}(prefix)
	}
	wg.Wait()
	close(results)
	ok := 0
	for e := range results {
		if e == nil {
			ok++
		}
	}
	if ok != 1 {
		t.Fatalf("lost-update prevention: %d succeeded", ok)
	}
}
func TestCourseCodePolicySerializesCourseWrites(t *testing.T) {
	f := newFixture(t, fixtureOpts{NoRequest: true})
	s := newTeachingSvc(t, f)
	p, _ := s.CourseCodePolicy(f.ctx)
	p, e := s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, append(p.Rules, codeRule("prefix", "ABC", 0, 7)), "เพิ่มรูปแบบชั่วคราว"})
	if e != nil {
		t.Fatal(e)
	}
	tx, e := f.Pool.Begin(f.ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer tx.Rollback(f.ctx)
	if _, e = tx.Exec(f.ctx, `SELECT id FROM course_code_policy WHERE id FOR UPDATE`); e != nil {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	go func() {
		_, e := f.Pool.Exec(ctx, `UPDATE teaching_courses SET code='ABC1234567' WHERE id=$1`, f.CourseID)
		done <- e
	}()
	select {
	case e := <-done:
		t.Fatalf("course write skipped policy lock: %v", e)
	case <-time.After(100 * time.Millisecond):
	}
	raw, _ := json.Marshal(p.Rules[:2])
	if _, e = tx.Exec(f.ctx, `UPDATE course_code_policy SET rules=$1 WHERE id`, raw); e != nil {
		t.Fatal(e)
	}
	if e = tx.Commit(f.ctx); e != nil {
		t.Fatal(e)
	}
	if e = <-done; e == nil {
		t.Fatal("stale validation admitted removed format")
	}
}

func TestCourseCodePolicyRechecksImportAfterRuleChange(t *testing.T) {
	f := newFixture(t, fixtureOpts{NoRequest: true})
	s := newTeachingSvc(t, f)
	p, _ := s.CourseCodePolicy(f.ctx)
	p, e := s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, append(p.Rules, codeRule("prefix", "TMP", 0, 7)), "เพิ่มเงื่อนไขชั่วคราว"})
	if e != nil {
		t.Fatal(e)
	}
	body := policyWorkbook(t, "TMP1234567")
	if _, _, e = s.prepareREGReview(f.ctx, f.TermID, body, nil); e != nil {
		t.Fatal(e)
	}
	if _, e = s.UpdateCourseCodePolicy(f.ctx, f.StaffID, CourseCodePolicyUpdate{p.Version, p.Rules[:2], "ลบเงื่อนไขก่อนนำเข้าจริง"}); e != nil {
		t.Fatal(e)
	}
	if _, _, e = s.prepareREGReview(f.ctx, f.TermID, body, nil); e == nil {
		t.Fatal("review reused obsolete rules")
	}
	if _, e = s.CommitImport(f.ctx, f.StaffID, f.TermID, "stale.xlsx", body, nil, nil); e == nil {
		t.Fatal("stale import committed")
	}
	var count int
	if e = f.Pool.QueryRow(f.ctx, `SELECT count(*) FROM teaching_courses WHERE code='TMP1234567'`).Scan(&count); e != nil || count != 0 {
		t.Fatalf("stale import persisted: %d %v", count, e)
	}
}
