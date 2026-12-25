package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"io"
	"net/http/httptest"
	"strings"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
	"testing"
)

func TestCourseMonthlyExportHTTP_IsolatesCourseAndMonth(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), audit.New(pool), config.Config{}, nil, nil)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	staff, lecturer, ta, other := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	for role, id := range map[string]uuid.UUID{"staff": staff, "lecturer": lecturer, "ta": ta, "other": other} {
		exec(`INSERT INTO users(id,email,first_name,last_name,study_level) VALUES($1,$2,$3,'ทดสอบ','undergrad')`, id, id.String()+"@monthly.test", role)
		r := role
		if role == "other" {
			r = "ta"
		}
		exec(`INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, r)
	}
	term, course, section, request, june, july := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	assignment, otherAssignment := uuid.New(), uuid.New()
	exec(`DELETE FROM pay_rates`)
	exec(`INSERT INTO pay_rates(effective_from,undergrad_regular,undergrad_special,graduate_regular,graduate_special_lumpsum,graduate_regular_hourly,daily_pay_cap_baht) VALUES('2020-01-01',40,50,50,12000,50,100000)`)
	exec(`INSERT INTO academic_terms(id,academic_year,semester,starts_on,ends_on,months,course_budget_cap_baht) VALUES($1,2569,1,'2026-06-01','2026-07-31',2,10000)`, term)
	exec(`INSERT INTO submission_periods(id,term_id,year_month,label,starts_on,due_date,is_closed) VALUES($1,$3,'2569-06','มิถุนายน 2569','2026-06-01','2026-06-30',true),($2,$3,'2569-07','กรกฎาคม 2569','2026-07-01','2099-07-31',false)`, june, july, term)
	exec(`INSERT INTO teaching_courses(id,term_id,code,name_th,level,credits,lecture_hrs,lab_hrs,self_hrs,num_students,num_students_regular,num_students_special) VALUES($1,$2,'CC363001','Monthly HTTP','undergrad',3,3,0,0,40,40,0)`, course, term)
	exec(`INSERT INTO sections(id,teaching_course_id,sec_no,track) VALUES($1,$2,'1','regular')`, section, course)
	exec(`INSERT INTO ta_requests(id,teaching_course_id,lecturer_id,reimburse_scope,status) VALUES($1,$2,$3,'both','approved')`, request, course, lecturer)
	exec(`INSERT INTO teaching_lecturers(teaching_course_id,lecturer_id,is_primary) VALUES($1,$2,true)`, course, lecturer)
	for i, id := range []uuid.UUID{ta, other} {
		a := assignment
		if i == 1 {
			a = otherAssignment
		}
		exec(`INSERT INTO ta_request_assignments(id,request_id,section_id,ta_id,level) VALUES($1,$2,$3,$4,'undergrad')`, a, request, section, id)
		exec(`INSERT INTO ta_workload_forms(id,assignment_id,check_work_hrs) VALUES(gen_random_uuid(),$1,20)`, a)
	}
	exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status) VALUES(gen_random_uuid(),$1,'2026-06-10','09:00','11:00',2,'review','approved'),(gen_random_uuid(),$1,'2026-07-10','09:00','12:00',3,'review','submitted'),(gen_random_uuid(),$2,'2026-07-11','09:00','13:00',4,'review','approved')`, assignment, otherAssignment)
	exec(`INSERT INTO submission_period_status(id,submission_period_id,ta_id,teaching_course_id,status) VALUES(gen_random_uuid(),$1,$2,$3,'staff_reviewed')`, june, ta, course)
	ready := func(id uuid.UUID, round int) {
		exec(`INSERT INTO ta_profiles(user_id,prefix,status,completed_at,current_round) VALUES($1,'นาย','approved',now(),1)`, id)
		exec(`INSERT INTO ta_documents(id,user_id,kind,filename,mime,size_bytes,storage_key,status) VALUES(gen_random_uuid(),$1,'creditor_form','claim.pdf','application/pdf',1,'fixture','approved')`, id)
		order := uuid.New()
		exec(`INSERT INTO appointment_orders(id,term_id,round_no,order_no,order_date,effective_date,ta_count) VALUES($1,$2,$3,'TEST','2569-06-01','2569-06-01',1)`, order, term, round)
		exec(`INSERT INTO appointment_order_items(id,appointment_order_id,teaching_course_id,ta_id) VALUES(gen_random_uuid(),$1,$2,$3)`, order, course, id)
	}
	ready(ta, 1)

	// A different course in June is unfinished. It must not block this course.
	blockedCourse, blockedSection, blockedRequest, blockedAssignment := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO teaching_courses(id,term_id,code,name_th,level,credits,num_students,num_students_regular,num_students_special) VALUES($1,$2,'CC363002','Other blocked course','undergrad',3,40,40,0)`, blockedCourse, term)
	exec(`INSERT INTO sections(id,teaching_course_id,sec_no,track) VALUES($1,$2,'1','regular')`, blockedSection, blockedCourse)
	exec(`INSERT INTO ta_requests(id,teaching_course_id,lecturer_id,reimburse_scope,status) VALUES($1,$2,$3,'both','approved')`, blockedRequest, blockedCourse, lecturer)
	exec(`INSERT INTO ta_request_assignments(id,request_id,section_id,ta_id,level) VALUES($1,$2,$3,$4,'undergrad')`, blockedAssignment, blockedRequest, blockedSection, other)
	exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status) VALUES(gen_random_uuid(),$1,'2026-06-11','09:00','10:00',1,'review','submitted')`, blockedAssignment)
	termReady, e := svc.Export.MonthlyPayoutReadiness(ctx, term, []string{"2026-06"})
	if e != nil || termReady.Ready {
		t.Fatalf("fixture must block the combined month: %+v %v", termReady, e)
	}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	h := &ExportHandler{Svc: svc}
	app.Use(func(c *fiber.Ctx) error { c.Locals(string(CtxUserID), staff); return c.Next() })
	app.Post("/exports/course/:id.zip", h.CourseZip)
	app.Get("/exports/course/:id/preview", h.CoursePreview)
	app.Get("/exports/course/:id/history", h.CourseHistory)
	requestHTTP := func(method, path string) (int, []byte) {
		t.Helper()
		res, e := app.Test(httptest.NewRequest(method, path, nil), -1)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, b
	}
	base := "/exports/course/" + course.String()
	for _, selection := range []string{"", "?months=2026-06,2026-07", "?months=2026-08", "?months=not-a-month"} {
		for _, suffix := range []string{".zip", "/preview"} {
			method := "GET"
			if suffix == ".zip" {
				method = "POST"
			}
			status, body := requestHTTP(method, base+suffix+selection)
			if status != 400 {
				t.Fatalf("invalid selection %s: %d %s", suffix+selection, status, body)
			}
		}
	}
	status, body := requestHTTP("GET", base+"/preview?months=2026-06")
	var preview struct {
		CanExport bool              `json:"can_export"`
		Total     float64           `json:"total_actual"`
		Selected  []string          `json:"selected_months"`
		Closed    bool              `json:"period_closed"`
		Rows      []json.RawMessage `json:"rows"`
	}
	if e = json.Unmarshal(body, &preview); e != nil || status != 200 || !preview.CanExport || !preview.Closed || preview.Total != 80 || len(preview.Rows) != 1 || len(preview.Selected) != 1 || preview.Selected[0] != "2026-06" {
		t.Fatalf("June preview: %d %s %v", status, body, e)
	}
	status, body = requestHTTP("GET", base+"/preview?months=2026-07")
	if e = json.Unmarshal(body, &preview); e != nil || status != 200 || preview.CanExport || preview.Closed {
		t.Fatalf("July must stay blocked: %d %s", status, body)
	}
	if status, body = requestHTTP("POST", base+".zip?months=2026-07"); status != 400 {
		t.Fatalf("open July: %d %s", status, body)
	}
	// A failed archive-history write must not leave financial locks behind.
	exec(`CREATE FUNCTION reject_course_test_batch() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic archive failure'; END $$`)
	exec(`CREATE TRIGGER reject_course_test_batch BEFORE INSERT ON export_batches FOR EACH ROW EXECUTE FUNCTION reject_course_test_batch()`)
	status, body = requestHTTP("POST", base+".zip?months=2026-06&formats=xlsx")
	if status != 500 {
		t.Fatalf("archive failure must refuse delivery: %d %s", status, body)
	}
	var locked int
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM export_month_ledger`).Scan(&locked); e != nil || locked != 0 {
		t.Fatalf("failed issue froze figures: %d %v", locked, e)
	}
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM submission_period_status WHERE status='exported'`).Scan(&locked); e != nil || locked != 0 {
		t.Fatalf("failed issue froze review cells: %d %v", locked, e)
	}
	exec(`DROP TRIGGER reject_course_test_batch ON export_batches`)
	exec(`DROP FUNCTION reject_course_test_batch()`)
	status, body = requestHTTP("POST", base+".zip?months=2026-06&formats=xlsx,docx")
	if status != 200 {
		t.Fatalf("June must ignore other course and July: %d %s", status, body)
	}
	z, e := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if e != nil {
		t.Fatal(e)
	}
	xlsx, docx := false, false
	for _, f := range z.File {
		xlsx = xlsx || strings.HasSuffix(f.Name, ".xlsx")
		docx = docx || strings.HasSuffix(f.Name, ".docx")
	}
	if !xlsx || !docx {
		t.Fatal("both document formats must be returned")
	}
	var n int
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM export_month_ledger WHERE teaching_course_id=$1 AND year_month='2026-06'`, course).Scan(&n); e != nil || n != 1 {
		t.Fatalf("June ledger: %d %v", n, e)
	}
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM export_month_ledger WHERE teaching_course_id=$1 OR year_month='2026-07'`, blockedCourse).Scan(&n); e != nil || n != 0 {
		t.Fatalf("unselected course/month frozen: %d %v", n, e)
	}
	status, historyBody := requestHTTP("GET", base+"/history")
	var history []service.ExportBatch
	if e = json.Unmarshal(historyBody, &history); e != nil || status != 200 || len(history) != 1 || history[0].Months[0] != "2026-06" || history[0].GeneratedByName == "" {
		t.Fatalf("history: %d %s", status, historyBody)
	}
	status, reprint := requestHTTP("POST", base+".zip?months=2026-06&formats=xlsx,docx")
	if status != 200 || !bytes.Equal(body, reprint) {
		t.Fatalf("reprint differs: %d", status)
	}
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM export_batches WHERE teaching_course_id=$1`, course).Scan(&n); e != nil || n != 1 {
		t.Fatalf("reprint created a new batch: %d %v", n, e)
	}
	if e = pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE actor_id=$1 AND action IN ('export.course','export.batch_download')`, staff).Scan(&n); e != nil || n != 2 {
		t.Fatalf("audit issue/download: %d %v", n, e)
	}
}
