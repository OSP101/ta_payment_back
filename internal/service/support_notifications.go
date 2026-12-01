package service

import (
	"context"
	"github.com/google/uuid"
	"ta-payment-back/internal/config"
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

// Notify the designated report inbox even when no agent is signed in or the
// conversation was already read. Detailed reports remain behind desk access.
func (c *Container) SendProblemReportEmail(ctx context.Context, ticket uuid.UUID) error {
	if c.Cfg.IsDemoSlot || !c.Mailer.Enabled() {
		return support.ErrEmailUnavailable
	}
	content := problemReportMail(c.Cfg.AppBaseURL, ticket)
	ctx = mail.WithDeliveryMeta(ctx, mail.DeliveryMeta{Source: "support_problem_report", JobID: ticket.String()})
	return c.Mailer.SendMessageContext(ctx, content)
}

func problemReportMail(baseURL string, ticket uuid.UUID) mail.Message {
	content := mailContent{
		Title:   "มีรายงานข้อผิดพลาดใหม่ใน COCO TAS",
		Body:    "มีผู้ใช้งานส่งรายงานข้อผิดพลาดเข้ามาแล้ว กรุณาเข้าสู่ศูนย์ช่วยเหลือเพื่อตรวจสอบรายละเอียด\nรหัสเรื่อง: " + ticket.String(),
		Link:    absoluteLink(config.PrimaryBaseURL(baseURL), "/support/tickets/"+ticket.String()),
		Closing: closingInform,
	}
	return mail.Message{To: support.ProblemReportRecipient, Subject: content.Title, HTML: renderMailHTML(content), Text: renderMailText(content)}
}
