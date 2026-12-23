package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
)

func TestMonthlySelection_HTTPFreezesOnlySelectedMonthAndKeepsIssuedTotals(t *testing.T) {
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
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	h := &ExportHandler{Svc: svc}
	app.Post("/exports/terms/:id/monthly-payout.zip", func(c *fiber.Ctx) error { c.Locals(string(CtxUserID), staff); return c.Next() }, h.MonthlyPayoutZip)
	issue := func(ym, formats string) (int, []byte) {
		t.Helper()
		res, e := app.Test(httptest.NewRequest("POST", "/exports/terms/"+term.String()+"/monthly-payout.zip?months="+ym+"&formats="+formats, nil), -1)
		if e != nil {
			t.Fatal(e)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, body
	}
	status, juneBody := issue("2026-06", "xlsx")
	if status != 200 {
		t.Fatalf("June must ignore unfinished July: %d %s", status, juneBody)
	}
	manifest := func(body []byte) map[string]any {
		t.Helper()
		z, e := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if e != nil {
			t.Fatal(e)
		}
		for _, f := range z.File {
			if f.Name == "manifest.json" {
				r, _ := f.Open()
				defer r.Close()
				var m map[string]any
				if e = json.NewDecoder(r).Decode(&m); e != nil {
					t.Fatal(e)
				}
				return m
			}
		}
		t.Fatal("manifest missing")
		return nil
	}
	if m := manifest(juneBody); m["year_month"] != "2026-06" || m["total_baht"] != float64(80) {
		t.Fatalf("June amount/scope %v", m)
	}
	var exported string
	pool.QueryRow(ctx, `SELECT status FROM submission_period_status WHERE submission_period_id=$1`, june).Scan(&exported)
	if exported != "exported" {
		t.Fatal("June not frozen")
	}
	var julyRows int
	pool.QueryRow(ctx, `SELECT count(*) FROM export_month_ledger WHERE year_month='2026-07'`).Scan(&julyRows)
	if julyRows != 0 {
		t.Fatal("June froze July")
	}
	var julyState string
	pool.QueryRow(ctx, `SELECT status FROM work_logs WHERE assignment_id=$1 AND work_date='2026-07-10'`, assignment).Scan(&julyState)
	if julyState != "submitted" {
		t.Fatal("July status changed")
	}
	status, _ = issue("2026-07", "xlsx")
	if status != 400 {
		t.Fatalf("unfinished July status%d", status)
	}
	var versions int
	pool.QueryRow(ctx, `SELECT count(*) FROM monthly_payout_batches`).Scan(&versions)
	if versions != 1 {
		t.Fatal("failed month created history/version")
	}
	ready(other, 2)
	exec(`UPDATE work_logs SET status='approved' WHERE to_char(work_date,'YYYY-MM')='2026-07'`)
	exec(`UPDATE submission_periods SET is_closed=true WHERE id=$1`, july)
	for _, id := range []uuid.UUID{ta, other} {
		exec(`INSERT INTO submission_period_status(id,submission_period_id,ta_id,teaching_course_id,status) VALUES(gen_random_uuid(),$1,$2,$3,'staff_reviewed')`, july, id, course)
	}
	status, julyBody := issue("2026-07", "docx")
	if status != 200 {
		t.Fatalf("July issue %d %s", status, julyBody)
	}
	if m := manifest(julyBody); m["year_month"] != "2026-07" || m["total_baht"] != float64(280) {
		t.Fatalf("July amount/scope %v", m)
	}
	outer, _ := zip.NewReader(bytes.NewReader(julyBody), int64(len(julyBody)))
	wordCount := 0
	for _, f := range outer.File {
		if !strings.HasSuffix(f.Name, ".zip") {
			continue
		}
		r, _ := f.Open()
		body, _ := io.ReadAll(r)
		r.Close()
		inner, e := zip.NewReader(bytes.NewReader(body), int64(len(body)))
		if e != nil {
			t.Fatal(e)
		}
		for _, doc := range inner.File {
			if strings.HasSuffix(doc.Name, ".xlsx") {
				t.Fatal("Word-only contains Excel")
			}
			if strings.HasSuffix(doc.Name, ".docx") {
				wordCount++
			}
		}
	}
	if wordCount == 0 {
		t.Fatal("Word claim missing")
	}
	status, again := issue("2026-06", "xlsx")
	if status != 200 || !bytes.Equal(again, juneBody) {
		t.Fatal("later month changed June archive")
	}
	var paid float64
	pool.QueryRow(ctx, `SELECT sum(total_baht) FROM monthly_payout_batches`).Scan(&paid)
	if paid != 360 {
		t.Fatalf("monthly claims do not reconcile: %.2f", paid)
	}
	history, e := svc.Export.MonthlyPayoutHistory(ctx, term, "2026-06", 0)
	if e != nil {
		t.Fatal(e)
	}
	if len(history.Batches) != 1 || len(history.Events) != 2 || history.Batches[0].TotalBaht != 80 {
		t.Fatalf("June history %+v", history)
	}
}
