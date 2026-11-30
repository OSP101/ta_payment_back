package service

import (
	"context"
	"errors"
	"github.com/google/uuid"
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
