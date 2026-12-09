package handler

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime/multipart"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/antivirus"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
)

func scheduleEvidencePDF() []byte {
	objects := []string{"<< /Type /Catalog /Pages 2 0 R >>", "<< /Type /Pages /Kids [3 0 R] /Count 1 >>", "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 200] /Resources << >> /Contents 4 0 R >>", "<< /Length 0 >>\nstream\n\nendstream"}
	var b bytes.Buffer
	b.WriteString("%PDF-1.7\n")
	offsets := []int{}
	for i, obj := range objects {
		offsets = append(offsets, b.Len())
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, obj)
	}
	xref := b.Len()
	fmt.Fprint(&b, "xref\n0 5\n0000000000 65535 f \n")
	for _, offset := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xref)
	return b.Bytes()
}
func TestScheduleChangeUpload_RequiresScannedPDFAndCommitsOneTicket(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), audit.New(pool), config.Config{}, nil, nil)
	user, term, course, order, client := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO users(id,email,first_name,last_name) VALUES($1,$2,'TA','Test')`, user, user.String()+"@example.test")
	exec(`INSERT INTO user_roles(user_id,role) VALUES($1,'ta')`, user)
	exec(`INSERT INTO academic_terms(id,academic_year,semester,is_active) VALUES($1,2569,2,true)`, term)
	exec(`INSERT INTO teaching_courses(id,term_id,code,name_th) VALUES($1,$2,'CP422032','Cloud')`, course, term)
	exec(`INSERT INTO ta_class_schedules(user_id,term_id,course_code,day_of_week,start_time,end_time) VALUES($1,$2,'OWN101',1,'09:00','12:00')`, user, term)
	exec(`INSERT INTO appointment_orders(id,term_id,round_no,order_no,order_date,effective_date,ta_count) VALUES($1,$2,1,'1',CURRENT_DATE,CURRENT_DATE,1)`, order, term)
	exec(`INSERT INTO appointment_order_items(id,appointment_order_id,teaching_course_id,ta_id) VALUES(gen_random_uuid(),$1,$2,$3)`, order, course, user)
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler, BodyLimit: 32 << 20})
	app.Use(func(c *fiber.Ctx) error { c.Locals(string(CtxUserID), user); return c.Next() })
	h := ScheduleChangeHandler{Svc: svc}
	app.Post("/changes", h.Create)
	send := func(name string, pdf []byte) int {
		t.Helper()
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		_ = w.WriteField("input", fmt.Sprintf(`{"client_id":%q,"term_id":%q,"course_code":"OWN101","action":"delete","reason":"REG timetable corrected","proposed_blocks":[]}`, client, term))
		if name != "" {
			f, _ := w.CreateFormFile("file", name)
			_, _ = f.Write(pdf)
		}
		_ = w.Close()
		req := httptest.NewRequest("POST", "/changes", &body)
		req.Header.Set("Content-Type", w.FormDataContentType())
		res, err := app.Test(req, 30000)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		if res.StatusCode >= 500 && res.StatusCode != 503 {
			t.Log(string(b))
		}
		return res.StatusCode
	}
	if code := send("reg.pdf", scheduleEvidencePDF()); code != 503 {
		t.Fatalf("AV unavailable: %d", code)
	}
	svc.AV = supportErrorScanner{}
	if code := send("", nil); code != 400 {
		t.Fatalf("missing PDF: %d", code)
	}
	if code := send("reg.png", []byte("image")); code != 400 {
		t.Fatalf("wrong type: %d", code)
	}
	if code := send("reg.pdf", []byte("%PDF-broken\n%%EOF")); code != 400 {
		t.Fatalf("malformed PDF: %d", code)
	}
	svc.AV = supportErrorScanner{err: &antivirus.ErrInfected{Signature: "synthetic"}}
	if code := send("reg.pdf", scheduleEvidencePDF()); code != 422 {
		t.Fatalf("infected PDF: %d", code)
	}
	svc.AV = supportErrorScanner{}
	if code := send("reg.pdf", scheduleEvidencePDF()); code != 201 {
		t.Fatalf("clean PDF: %d", code)
	}
	if code := send("reg.pdf", scheduleEvidencePDF()); code != 201 {
		t.Fatalf("retry: %d", code)
	}
	var count int
	for _, table := range []string{"ta_schedule_change_requests", "support_tickets", "support_messages", "support_attachments"} {
		if err = pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s count=%d: %v", table, count, err)
		}
	}
	client = uuid.New()
	if code := send("reg.pdf", scheduleEvidencePDF()); code != 409 {
		t.Fatalf("duplicate pending: %d", code)
	}
}
