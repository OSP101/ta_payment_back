package support

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Fixed by the application's owner, never accepted from browser input.
const ProblemReportRecipient = "supphitan.p@kkumail.com"

func validProblemReport(body string) bool {
	start := strings.LastIndex(body, "\n\n{")
	payload := strings.TrimSpace(body)
	if start >= 0 {
		payload = body[start+2:]
	} else if !strings.HasPrefix(payload, "{") {
		return false
	}
	var report struct {
		Message string            `json:"message"`
		Page    string            `json:"page"`
		At      string            `json:"at"`
		Release string            `json:"release"`
		History []json.RawMessage `json:"history"`
	}
	return json.Unmarshal([]byte(payload), &report) == nil && report.Message != "" && validPath(report.Page) && report.Page != "" && report.At != "" && report.Release != "" && report.History != nil
}

type SendProblemReportEmail func(context.Context, uuid.UUID) error

// The job is inserted in the same transaction as the report. Retried client
// requests reuse the existing message and cannot enqueue a second job.
// SMTP is at-least-once: a crash after SMTP acceptance can still resend mail.
func (s *Service) ProcessProblemReportEmail(ctx context.Context, send SendProblemReportEmail) error {
	if send == nil {
		return ErrInvalid
	}
	var message, ticket uuid.UUID
	token := uuid.New()
	err := s.Pool.QueryRow(ctx, `WITH due AS (
 SELECT message_id FROM support_problem_report_email WHERE sent_at IS NULL AND available_at<=now()
 AND (lease_until IS NULL OR lease_until<now()) ORDER BY available_at LIMIT 1 FOR UPDATE SKIP LOCKED)
 UPDATE support_problem_report_email j SET lease_token=$1,lease_until=now()+interval '2 minutes',attempts=attempts+1
 FROM due WHERE j.message_id=due.message_id RETURNING j.message_id,j.ticket_id`, token).Scan(&message, &ticket)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	delivery, cancel := context.WithTimeout(ctx, 45*time.Second)
	deliveryErr := send(delivery, ticket)
	cancel()
	done, finish := context.WithTimeout(context.Background(), 5*time.Second)
	defer finish()
	_, err = s.Pool.Exec(done, `UPDATE support_problem_report_email SET
 sent_at=CASE WHEN $3 THEN now() ELSE sent_at END,
 available_at=now()+CASE WHEN $4 THEN interval '30 seconds' ELSE LEAST(attempts,30)*interval '1 minute' END,
 attempts=CASE WHEN $4 THEN GREATEST(attempts-1,0) ELSE attempts END,
 lease_token=NULL,lease_until=NULL WHERE message_id=$1 AND lease_token=$2`, message, token, deliveryErr == nil, errors.Is(deliveryErr, ErrEmailUnavailable))
	if deliveryErr != nil && !errors.Is(deliveryErr, ErrEmailUnavailable) {
		slog.Warn("problem report email deferred", "ticket_id", ticket, "message_id", message)
	}
	return err
}

func (s *Service) RunProblemReportEmails(ctx context.Context, send SendProblemReportEmail) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := s.ProcessProblemReportEmail(ctx, send); err != nil && ctx.Err() == nil {
				slog.Error("problem report email worker failed")
			}
		}
	}
}
