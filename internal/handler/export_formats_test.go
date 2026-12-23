package handler

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
)

func TestExportFormats_InvalidChoiceRejectedBeforeDatabase(t *testing.T) {
	h := &ExportHandler{}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	app.Post("/course/:id.zip", h.CourseZip)
	app.Post("/month/:id", h.MonthlyPayoutZip)
	app.Get("/batch/:id", h.BatchDownload)
	for _, tc := range []struct{ method, path string }{{"POST", "/course/invalid.zip"}, {"POST", "/month/invalid"}, {"GET", "/batch/invalid"}} {
		response, e := app.Test(httptest.NewRequest(tc.method, tc.path+"?formats=pdf", nil))
		if e != nil {
			t.Fatal(e)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 400 || !strings.Contains(string(body), "xlsx") {
			t.Fatalf("%s status%d body%s", tc.path, response.StatusCode, body)
		}
	}
}

func TestExportFormats_ArchivedBatchUsesFrozenWorkbook(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), audit.New(pool), config.Config{}, nil, nil)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, query, args...); e != nil {
			t.Fatal(e)
		}
	}
	actor, term, course, batch := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO users(id,email,first_name,last_name) VALUES($1,'word-staff@test.local','เจ้าหน้าที่','ทดสอบ')`, actor)
	exec(`INSERT INTO academic_terms(id,academic_year,semester,starts_on,ends_on) VALUES($1,2569,1,'2026-06-01','2026-10-31')`, term)
	exec(`INSERT INTO teaching_courses(id,term_id,code,name_th,credits,lecture_hrs,lab_hrs,self_hrs) VALUES($1,$2,'CC363001','ทดสอบเอกสาร',3,3,0,0)`, course, term)
	workbook := excelize.NewFile()
	defer workbook.Close()
	workbook.SetCellValue("Sheet1", "A1", "ยอดเอกสารเดิม 1,234.56 บาท")
	wbuf, _ := workbook.WriteToBuffer()
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	entry, _ := zw.Create("เบิกจ่าย.xlsx")
	entry.Write(wbuf.Bytes())
	zw.Close()
	key, _, e := store.Save("export_batches", "original.zip", bytes.NewReader(archive.Bytes()))
	if e != nil {
		t.Fatal(e)
	}
	exec(`INSERT INTO export_batches(id,teaching_course_id,file_path,file_name,ta_count,total_baht,generated_by,months) VALUES($1,$2,$3,'original.zip',1,1234.56,$4,ARRAY['2026-06'])`, batch, course, key, actor)
	h := &ExportHandler{Svc: svc}
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	app.Get("/batch/:id", func(c *fiber.Ctx) error { c.Locals(string(CtxUserID), actor); return c.Next() }, h.BatchDownload)
	// Changing live rates cannot affect an alternate rendering of an archive.
	exec(`UPDATE pay_rates SET undergrad_regular=999`)
	for _, formats := range []string{"xlsx", "docx", "xlsx,docx"} {
		t.Run(formats, func(t *testing.T) {
			res, e := app.Test(httptest.NewRequest("GET", "/batch/"+batch.String()+"?formats="+formats, nil), -1)
			if e != nil {
				t.Fatal(e)
			}
			body, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode != 200 {
				t.Fatalf("status%d %s", res.StatusCode, body)
			}
			if res.Header.Get("Content-Type") != "application/zip" {
				t.Fatal("wrong content type")
			}
			if strings.Contains(formats, "docx") && !strings.Contains(res.Header.Get("Content-Disposition"), "docx.zip") {
				t.Fatal("wrong Word download name")
			}
			z, e := zip.NewReader(bytes.NewReader(body), int64(len(body)))
			if e != nil {
				t.Fatal(e)
			}
			hasXLSX, hasDOCX := false, false
			for _, f := range z.File {
				hasXLSX = hasXLSX || strings.HasSuffix(f.Name, ".xlsx")
				if strings.HasSuffix(f.Name, ".docx") {
					hasDOCX = true
					r, _ := f.Open()
					doc, _ := io.ReadAll(r)
					r.Close()
					dz, e := zip.NewReader(bytes.NewReader(doc), int64(len(doc)))
					if e != nil {
						t.Fatal(e)
					}
					for _, p := range dz.File {
						if p.Name == "word/document.xml" {
							r, _ := p.Open()
							xml, _ := io.ReadAll(r)
							r.Close()
							if !bytes.Contains(xml, []byte("ยอดเอกสารเดิม 1,234.56 บาท")) {
								t.Fatal("frozen amount changed")
							}
						}
					}
				}
			}
			if hasXLSX != strings.Contains(formats, "xlsx") || hasDOCX != strings.Contains(formats, "docx") {
				t.Fatal("formats ignored")
			}
		})
	}
	r, e := store.Open(key)
	if e != nil {
		t.Fatal(e)
	}
	saved, _ := io.ReadAll(r)
	r.Close()
	if !bytes.Equal(saved, archive.Bytes()) {
		t.Fatal("canonical archive overwritten")
	}
	var count int
	var total float64
	if e = pool.QueryRow(ctx, `SELECT count(*),sum(total_baht) FROM export_batches`).Scan(&count, &total); e != nil {
		t.Fatal(e)
	}
	if count != 1 || total != 1234.56 {
		t.Fatal("download created a financial revision")
	}
}
