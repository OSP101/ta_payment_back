package handler

import (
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

func TestMyCompensationRoute_OwnAmountsPrivateAndOtherUsersForbidden(t *testing.T) {
	pool := testutil.NewPool(t)
	ctx := context.Background()
	store, err := storage.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	aud := audit.New(pool)
	svc := service.NewContainer(pool, store, mail.New(config.Config{}), aud, config.Config{JWTSecret: "compensation-route-isolated-test-secret"}, nil, nil)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, e := pool.Exec(ctx, sql, args...); e != nil {
			t.Fatal(e)
		}
	}
	ta, other, staff := uuid.New(), uuid.New(), uuid.New()
	people := map[string]uuid.UUID{"ta": ta, "other": other, "staff": staff}
	sessions := map[string]uuid.UUID{}
	for name, id := range people {
		exec(`INSERT INTO users(id,email,first_name,last_name,is_active,profile_completed,must_change_password,study_level) VALUES($1,$2,$3,'test',true,true,false,'undergrad')`, id, id.String()+"@example.test", name)
		role := "ta"
		if name == "staff" {
			role = "staff"
		}
		exec(`INSERT INTO user_roles(user_id,role) VALUES($1,$2::role_code)`, id, role)
		sessions[name], err = svc.Sessions.CreateAndSupersede(ctx, id, time.Hour, "127.0.0.1", "test")
		if err != nil {
			t.Fatal(err)
		}
	}
	term, course, section, request, assignment := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`DELETE FROM pay_rates`)
	exec(`INSERT INTO pay_rates(effective_from,undergrad_regular,undergrad_special,graduate_regular,graduate_special_lumpsum,graduate_regular_hourly,daily_pay_cap_baht) VALUES('2020-01-01',50,50,50,12000,50,100000)`)
	exec(`INSERT INTO academic_terms(id,academic_year,semester,starts_on,ends_on,months,course_budget_cap_baht) VALUES($1,2569,1,'2026-06-01','2026-10-31',5,100)`, term)
	exec(`INSERT INTO teaching_courses(id,term_id,code,name_th,level,credits,lecture_hrs,lab_hrs,self_hrs,num_students,num_students_regular,num_students_special) VALUES($1,$2,'CC363001','Compensation test','undergrad',3,3,0,0,40,40,0)`, course, term)
	exec(`INSERT INTO sections(id,teaching_course_id,sec_no,track) VALUES($1,$2,'1','regular')`, section, course)
	exec(`INSERT INTO ta_requests(id,teaching_course_id,lecturer_id,reimburse_scope,status) VALUES($1,$2,$3,'both','approved')`, request, course, staff)
	exec(`INSERT INTO ta_request_assignments(id,request_id,section_id,ta_id,level) VALUES($1,$2,$3,$4,'undergrad')`, assignment, request, section, ta)
	exec(`INSERT INTO ta_workload_forms(id,assignment_id,check_work_hrs) VALUES(gen_random_uuid(),$1,20)`, assignment)
	exec(`INSERT INTO work_logs(id,assignment_id,work_date,start_time,end_time,hours,activity,status) VALUES(gen_random_uuid(),$1,'2026-06-10','09:00','12:00',3,'review','approved')`, assignment)
	app := fiber.New(fiber.Config{ErrorHandler: ErrorHandler})
	MountAPI(app.Group("/api/v1"), svc, nil, func(c *fiber.Ctx) error {
		name := c.Get("X-Test-Actor")
		role := "ta"
		if name == "staff" {
			role = "staff"
		}
		c.Locals(string(CtxUserID), people[name])
		c.Locals(string(CtxSessionID), sessions[name])
		c.Locals(string(CtxRoles), []string{role})
		return c.Next()
	}, rbac.New(pool), aud)
	for _, name := range []string{"ta", "other", "staff"} {
		req := httptest.NewRequest("GET", "/api/v1/me/teaching-courses/"+course.String()+"/compensation?ta_id="+other.String(), nil)
		req.Header.Set("X-Test-Actor", name)
		res, e := app.Test(req, 10000)
		if e != nil {
			t.Fatal(e)
		}
		body, e := io.ReadAll(res.Body)
		res.Body.Close()
		if e != nil {
			t.Fatal(e)
		}
		if name != "ta" {
			if res.StatusCode != 403 {
				t.Fatalf("%s: %d %s", name, res.StatusCode, body)
			}
			continue
		}
		if res.StatusCode != 200 {
			t.Fatalf("own summary: %d %s", res.StatusCode, body)
		}
		if res.Header.Get("Cache-Control") != "private, no-store" {
			t.Fatal("personal money must not be cacheable")
		}
		var got service.TACompensation
		if e = json.Unmarshal(body, &got); e != nil {
			t.Fatal(e)
		}
		if got.Committed == nil || got.Committed.EarnedBaht != 150 || got.Committed.ClaimableBaht != 100 || got.Committed.ShortfallBaht != 50 {
			t.Fatalf("wrong own amount: %+v", got.Committed)
		}
		if strings.Contains(string(body), other.String()) {
			t.Fatal("ta_id query parameter must not select another person's figures")
		}
	}
}
