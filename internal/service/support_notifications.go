package service

import (
	"context"
	"github.com/google/uuid"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/support"
)

// Keep demo notices local; production uses the same SMTP/template/audit path
// as all other application mail. Disabled SMTP must never look delivered.
func (c *Container) SendSupportEmail(ctx context.Context, user uuid.UUID, title, body, link string) error {
	if c.Cfg.IsDemoSlot || !c.Mailer.Enabled() {
		return support.ErrEmailUnavailable
	}
	ctx = mail.WithDeliveryMeta(ctx, mail.DeliveryMeta{Source: "support", UserID: user.String()})
	return c.Notify.SendEmailOnly(ctx, user, title, body, link)
}
