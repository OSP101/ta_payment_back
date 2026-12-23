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
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/rbac"
	"ta-payment-back/internal/service"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/testutil"
)

func TestMonthlyHistory_RolesScopeVersionsAuditAndFrozenDownloads(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, e := storage.NewLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	aud := audit.New(pool)
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), aud, config.Config{JWTSecret: "monthly-history-isolated-tests"}, nil, nil)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, q, args...); e != nil {
			t.Fatal(e)
		}
	}
	people, sessions := map[string]uuid.UUID{}, map[string]uuid.UUID{}
	for _, role := range []string{"admin", "staff", "ta", "lecturer"} {
		id := uuid.New()
		people[role] = id
		exec(`INSERT INTO users(id,email,first_name,last_name,is_active,profile_completed,must_change_password) VALUES($1,$2,$3,'ทดสอบ',true,true,false)`, id, id.String()+"@test.local", role)
		exec(`INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, role)
		sessions[role], e = svc.Sessions.CreateAndSupersede(ctx, id, time.Hour, "127.0.0.1", "test")
		if e != nil {
			t.Fatal(e)
		}
	}
	term, foreign, course := uuid.New(), uuid.New(), uuid.New()
	for i, id := range []uuid.UUID{term, foreign} {
		exec(`INSERT INTO academic_terms(id,academic_year,semester,starts_on,ends_on) VALUES($1,2569,$2,'2026-06-01','2026-07-31')`, id, i+1)
	}
	exec(`INSERT INTO submission_periods(id,term_id,year_month,label,starts_on,due_date,is_closed) VALUES(gen_random_uuid(),$1,'2569-06','มิถุนายน 2569','2026-06-01','2026-06-30',true),(gen_random_uuid(),$1,'2569-07','กรกฎาคม 2569','2026-07-01','2099-07-31',false)`, term)
	exec(`INSERT INTO teaching_courses(id,term_id,code,name_th,credits,lecture_hrs,lab_hrs,self_hrs) VALUES($1,$2,'CC363001','Monthly history',3,3,0,0)`, course, term)
	bodies := map[uuid.UUID][]byte{}
	keys := map[uuid.UUID]string{}
	ids := []uuid.UUID{uuid.New(), uuid.New(), uuid.New(), uuid.New()}
	for i, id := range ids {
		scope, ym, version := term, "2026-06", i+1
		if i == 2 {
			ym = "2026-07"
			version = 1
		}
		if i == 3 {
			scope = foreign
			version = 1
		}
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		w, _ := z.Create("claim.txt")
		w.Write([]byte("frozen " + id.String()))
		z.Close()
		bodies[id] = buf.Bytes()
		key, _, e := store.Save("monthly_payout_batches", id.String()+".zip", bytes.NewReader(buf.Bytes()))
		if e != nil {
			t.Fatal(e)
		}
		keys[id] = key
		exec(`INSERT INTO monthly_payout_batches(id,term_id,year_month,version,file_path,file_name,course_ids,total_baht,generated_by) VALUES($1,$2,$3,$4,$5,$6,$7,1234.56,$8)`, id, scope, ym, version, key, id.String()+".zip", []uuid.UUID{course}, people["staff"])
		actor := people["staff"]
		if e = aud.Log(ctx, audit.Entry{ActorID: &actor, Action: "export.month", Entity: "academic_term", EntityID: scope.String(), After: map[string]any{"month": ym, "version": version, "batch_id": id, "actor_name": "ชื่อผู้ส่งออกขณะออกเอกสาร", "formats": "xlsx"}}); e != nil {
			t.Fatal(e)
		}
	}
	exec(`UPDATE users SET first_name='ชื่อที่เปลี่ยนภายหลัง' WHERE id=$1`, people["staff"])
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	MountAPI(app.Group("/api/v1"), svc, nil, func(c *fiber.Ctx) error {
		role := c.Get("X-Test-Role")
		id, ok := people[role]
		if !ok {
			return fiber.ErrUnauthorized
		}
		c.Locals(string(CtxUserID), id)
		c.Locals(string(CtxSessionID), sessions[role])
		c.Locals(string(CtxRoles), []string{role})
		return c.Next()
	}, rbac.New(pool), aud)
	views := map[string]string{}
	request := func(role, method, url string) (int, []byte, string) {
		t.Helper()
		req := httptest.NewRequest(method, "/api/v1"+url, nil)
		req.Header.Set("X-Test-Role", role)
		if views[role] != "" {
			req.Header.Set("X-Edit-Views", views[role])
		}
		res, e := app.Test(req, 10000)
		if e != nil {
			t.Fatal(e)
		}
		if value := res.Header.Get("X-Edit-Views"); value != "" {
			views[role] = value
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		return res.StatusCode, body, res.Header.Get("Content-Disposition")
	}
	historyURL := "/exports/terms/" + term.String() + "/monthly-payout/history?months=2026-06"
	previewURL := "/exports/terms/" + term.String() + "/monthly-payout/preview?months=2026-06"
	downloadURL := "/exports/monthly-payout/" + ids[0].String() + "/download"
	for _, role := range []string{"ta", "lecturer", ""} {
		for _, endpoint := range []struct{ method, url string }{{"GET", historyURL}, {"GET", previewURL}, {"POST", downloadURL}} {
			status, _, _ := request(role, endpoint.method, endpoint.url)
			want := 403
			if role == "" {
				want = 401
			}
			if status != want {
				t.Fatalf("role %q %s got%d want%d", role, endpoint.url, status, want)
			}
		}
	}
	for _, role := range []string{"staff", "admin"} {
		status, body, _ := request(role, "GET", historyURL)
		if status != 200 {
			t.Fatalf("history %d %s", status, body)
		}
		var got service.MonthlyPayoutHistory
		if e = json.Unmarshal(body, &got); e != nil {
			t.Fatal(e)
		}
		if len(got.Batches) != 2 || got.Batches[0].Version != 2 || len(got.Events) != 2 {
			t.Fatalf("month/term scope: %+v", got)
		}
		if got.Batches[0].GeneratedByName != "ชื่อผู้ส่งออกขณะออกเอกสาร" || got.Events[0].ActorName != "ชื่อผู้ส่งออกขณะออกเอกสาร" {
			t.Fatal("actor snapshot was replaced by current name")
		}
		if strings.Contains(string(body), "file_path") || strings.Contains(string(body), keys[ids[0]]) {
			t.Fatal("private storage key disclosed")
		}
	}
	status, body, name := request("staff", "POST", downloadURL)
	if status != 200 || !bytes.Equal(body, bodies[ids[0]]) || !strings.Contains(name, ids[0].String()) {
		t.Fatalf("older version repriced or replaced: status%d", status)
	}
	var month, actorName string
	var version int
	if e = pool.QueryRow(ctx, `SELECT after->>'month',(after->>'version')::int,after->>'actor_name' FROM audit_logs WHERE action='export.month_reprint' ORDER BY id DESC LIMIT 1`).Scan(&month, &version, &actorName); e != nil {
		t.Fatal(e)
	}
	if month != "2026-06" || version != 1 || actorName != "ชื่อที่เปลี่ยนภายหลัง ทดสอบ" {
		t.Fatal("download audit identity/scope incorrect")
	}
	// Selecting the month endpoint still returns its latest issued version.
	status, body, _ = request("staff", "POST", "/exports/terms/"+term.String()+"/monthly-payout.zip?months=2026-06")
	if status != 200 || !bytes.Equal(body, bodies[ids[1]]) {
		t.Fatalf("latest reprint status%d %s", status, body)
	}
	var count int
	pool.QueryRow(ctx, `SELECT count(*) FROM monthly_payout_batches`).Scan(&count)
	if count != 4 {
		t.Fatal("reprints created financial versions")
	}
	for i := 0; i < 55; i++ {
		actor := people["staff"]
		if e = aud.Log(ctx, audit.Entry{ActorID: &actor, Action: "export.month_reprint", Entity: "academic_term", EntityID: term.String(), After: map[string]any{"month": "2026-06", "version": 1, "actor_name": "เจ้าหน้าที่"}}); e != nil {
			t.Fatal(e)
		}
	}
	status, body, _ = request("staff", "GET", historyURL)
	var first service.MonthlyPayoutHistory
	json.Unmarshal(body, &first)
	if status != 200 || len(first.Events) != 50 || !first.HasMore {
		t.Fatal("history silently truncated")
	}
	status, body, _ = request("staff", "GET", historyURL+"&offset=50")
	var second service.MonthlyPayoutHistory
	json.Unmarshal(body, &second)
	if status != 200 || len(second.Events) == 0 || second.HasMore || first.Events[49].ID == second.Events[0].ID {
		t.Fatal("history pagination incorrect")
	}
	for _, bad := range []string{"", "2026-06,2026-07", "2026-13", "bad"} {
		status, _, _ := request("staff", "GET", "/exports/terms/"+term.String()+"/monthly-payout/history?months="+bad)
		if status != 400 {
			t.Fatalf("bad scope %q status%d", bad, status)
		}
	}
	if e = store.Delete(keys[ids[0]]); e != nil {
		t.Fatal(e)
	}
	status, _, _ = request("staff", "POST", downloadURL)
	if status != 404 {
		t.Fatalf("missing archive status%d", status)
	}
}

func TestMonthlyHistory_ReadOnlyDownloadDoesNotExemptIssuing(t *testing.T) {
	app := fiber.New()
	handler := func(c *fiber.Ctx) error { return c.JSON(fiber.Map{"read_only": editReadOnlyRequest(c)}) }
	app.Post("/api/v1/exports/monthly-payout/:id/download", handler)
	app.Post("/api/v1/exports/terms/:id/monthly-payout.zip", handler)
	app.Post("/api/v1/exports/monthly-payout/:id/download/confirm", handler)
	for _, tc := range []struct {
		path     string
		readOnly bool
	}{{"/exports/monthly-payout/1/download", true}, {"/exports/terms/1/monthly-payout.zip", false}, {"/exports/monthly-payout/1/download/confirm", false}} {
		res, e := app.Test(httptest.NewRequest("POST", "/api/v1"+tc.path, nil))
		if e != nil {
			t.Fatal(e)
		}
		var got struct {
			ReadOnly bool `json:"read_only"`
		}
		e = json.NewDecoder(res.Body).Decode(&got)
		res.Body.Close()
		if e != nil || got.ReadOnly != tc.readOnly {
			t.Fatalf("%s read_only%v expected%v", tc.path, got.ReadOnly, tc.readOnly)
		}
	}
}
