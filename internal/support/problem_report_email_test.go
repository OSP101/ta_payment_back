package support

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

const syntheticProblemReport = "กดบันทึกแล้วพบปัญหา\n\n{\"message\":\"Synthetic error\",\"page\":\"/ta\",\"at\":\"2026-12-01T10:00:00Z\",\"release\":\"test\",\"history\":[]}"

func TestProblemReportValidation(t *testing.T) {
	if !validProblemReport(syntheticProblemReport) {
		t.Fatal("valid report rejected")
	}
	for _, body := range []string{"ordinary chat", "\n\nnull", "note\n\n{}", "note\n\n{\"message\":\"x\"}"} {
		if validProblemReport(body) {
			t.Fatal("invalid report accepted")
		}
	}
}

func TestProblemReportEmailDurableIdempotentRetry(t *testing.T) {
	s, ctx, user := setup(t)
	actor := user("ta")
	ticket := ticketFor(t, s, ctx, actor)
	var count int
	checkCount := func(want int) {
		t.Helper()
		if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM support_problem_report_email`).Scan(&count); err != nil || count != want {
			t.Fatalf("jobs=%d want=%d err=%v", count, want, err)
		}
	}
	checkCount(0) // Ticket creation alone is not a submitted report.
	if _, err := s.Send(ctx, actor, ticket, SendInput{ClientID: uuid.New(), Body: syntheticProblemReport}); err != nil {
		t.Fatal(err)
	}
	checkCount(0) // Ordinary chat does not alert the designated inbox.
	if _, err := s.Send(ctx, actor, ticket, SendInput{ClientID: uuid.New(), Body: "ordinary chat", ProblemReport: true}); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	checkCount(0)
	in := SendInput{ClientID: uuid.New(), Body: syntheticProblemReport, ProblemReport: true}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.Send(ctx, actor, ticket, in); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	checkCount(1)
	changed := in
	changed.ProblemReport = false
	if _, err := s.Send(ctx, actor, ticket, changed); !errors.Is(err, ErrConflict) {
		t.Fatal("report flag not part of idempotency hash", err)
	}
	send := func(_ context.Context, id uuid.UUID) error {
		if id != ticket {
			t.Error("wrong ticket")
		}
		return errors.New("synthetic SMTP outage")
	}
	if err := s.ProcessProblemReportEmail(ctx, send); err != nil {
		t.Fatal(err)
	}
	var pending bool
	var attempts int
	if err := s.Pool.QueryRow(ctx, `SELECT sent_at IS NULL AND available_at>now() AND lease_token IS NULL,attempts FROM support_problem_report_email`).Scan(&pending, &attempts); err != nil || !pending || attempts != 1 {
		t.Fatal(pending, attempts, err)
	}
	due := func() {
		t.Helper()
		if _, err := s.Pool.Exec(ctx, `UPDATE support_problem_report_email SET available_at=now()-interval '1 second'`); err != nil {
			t.Fatal(err)
		}
	}
	due()
	if err := s.ProcessProblemReportEmail(ctx, func(context.Context, uuid.UUID) error { return ErrEmailUnavailable }); err != nil {
		t.Fatal(err)
	}
	if err := s.Pool.QueryRow(ctx, `SELECT attempts FROM support_problem_report_email`).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatal("disabled SMTP consumed retry", attempts, err)
	}
	due()
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.ProcessProblemReportEmail(ctx, func(context.Context, uuid.UUID) error { close(entered); <-release; return nil })
	}()
	<-entered
	if err := s.ProcessProblemReportEmail(ctx, func(context.Context, uuid.UUID) error { t.Error("leased job delivered twice"); return nil }); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := s.Pool.QueryRow(ctx, `SELECT sent_at IS NOT NULL AND lease_token IS NULL FROM support_problem_report_email`).Scan(&pending); err != nil || !pending {
		t.Fatal("not marked sent", err)
	}
	if err := s.ProcessProblemReportEmail(ctx, func(context.Context, uuid.UUID) error { t.Error("completed job resent"); return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestProblemReportEmailWithoutDescription(t *testing.T) {
	s, ctx, user := setup(t)
	actor := user("ta")
	ticket := ticketFor(t, s, ctx, actor)
	body := syntheticProblemReport[strings.LastIndex(syntheticProblemReport, "\n\n{"):]
	if _, err := s.Send(ctx, actor, ticket, SendInput{ClientID: uuid.New(), Body: body, ProblemReport: true}); err != nil {
		t.Fatal(err)
	}
	var jobs int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM support_problem_report_email`).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatal(jobs, err)
	}
}
