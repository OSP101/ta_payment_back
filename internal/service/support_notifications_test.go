package service

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"strings"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/support"
	"testing"
)

func TestSupportDemoAndDisabledSMTPNeverSend(t *testing.T) {
	// Notify is deliberately nil: either guarded path reaching delivery panics.
	for _, demo := range []bool{true, false} {
		cfg := config.Config{IsDemoSlot: demo}
		if demo {
			cfg.SMTPHost = "127.0.0.1"
			cfg.SMTPPort = 1
		}
		c := Container{Cfg: cfg, Mailer: mail.New(cfg)}
		e := c.SendSupportEmail(context.Background(), uuid.New(), "Synthetic support notice", "No private chat body", "/support")
		if !errors.Is(e, support.ErrEmailUnavailable) {
			t.Fatal("demo/disabled delivery was not deferred", e)
		}
	}
}

func TestProblemReportMailRecipientAndLink(t *testing.T) {
	ticket := uuid.New()
	msg := problemReportMail("https://tas.example.test/, http://localhost:3000", ticket)
	if msg.To != "supphitan.p@kkumail.com" {
		t.Fatal("wrong recipient", msg.To)
	}
	for _, body := range []string{msg.HTML, msg.Text} {
		if !strings.Contains(body, "https://tas.example.test/support/tickets/"+ticket.String()) {
			t.Fatal("missing report link")
		}
		if strings.Contains(body, "localhost") {
			t.Fatal("secondary origin exposed")
		}
	}
}

func TestProblemReportMailDemoAndDisabledSMTP(t *testing.T) {
	for _, demo := range []bool{true, false} {
		cfg := config.Config{IsDemoSlot: demo}
		if demo {
			cfg.SMTPHost = "127.0.0.1"
			cfg.SMTPPort = 1
		}
		c := Container{Cfg: cfg, Mailer: mail.New(cfg)}
		if err := c.SendProblemReportEmail(context.Background(), uuid.New()); !errors.Is(err, support.ErrEmailUnavailable) {
			t.Fatal(err)
		}
	}
}
