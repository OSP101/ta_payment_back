// support-check sends one explicitly requested Help Center test email using the
// application SMTP/template/delivery-audit path. It never creates chat content.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/db"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/service"
)

func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, "support-check:", e)
		os.Exit(1)
	}
}
func run() error {
	to := flag.String("to", "", "single requested recipient, must be an active application account")
	actorEmail := flag.String("actor-email", "", "active admin/staff actor; omit only if exactly one active admin exists")
	send := flag.Bool("send", false, "send one real email; otherwise preview only")
	flag.Parse()
	if *to == "" {
		return errors.New("-to is required")
	}
	cfg, e := config.Load()
	if e != nil {
		return errors.New("invalid configuration (secrets omitted)")
	}
	if cfg.IsDemoSlot {
		return errors.New("live test is disabled in demo")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pool, e := db.Connect(ctx, cfg.DatabaseURL)
	if e != nil {
		return errors.New("database connection failed (credentials omitted)")
	}
	defer pool.Close()
	actor, e := service.NewTAAccountBatch(pool, cfg).ResolveActor(ctx, *actorEmail)
	if e != nil {
		return e
	}
	var recipient uuid.UUID
	if e = pool.QueryRow(ctx, `SELECT id FROM users WHERE lower(email)=lower($1) AND is_active AND deleted_at IS NULL`, *to).Scan(&recipient); e != nil {
		return errors.New("recipient must be an active application account")
	}
	mailer := mail.New(cfg)
	if !mailer.Enabled() {
		return errors.New("SMTP is disabled")
	}
	if !*send {
		fmt.Printf("Ready to send one Help Center test to %s; add -send to deliver.\n", *to)
		return nil
	}
	aud := audit.New(pool)
	svc := service.NewContainer(pool, nil, mailer, aud, cfg, nil, nil)
	e = svc.SendSupportEmail(ctx, recipient, "ทดสอบการแจ้งเตือนจากศูนย์ช่วยเหลือ", "อีเมลนี้เป็นการทดสอบตามคำขอของผู้ดูแล เพื่อยืนยันว่าการแจ้งเตือนศูนย์ช่วยเหลือส่งผ่านระบบอีเมลได้ ไม่มีเนื้อหาหรือไฟล์จากบทสนทนาจริง", "/support")
	entry := audit.Entry{ActorID: &actor, Action: "support.test_email", Entity: "user", EntityID: recipient.String(), After: map[string]any{"accepted_by_smtp": e == nil}}
	if auditErr := aud.Log(ctx, entry); auditErr != nil {
		return errors.New("test completed but audit write failed; inspect delivery audit before retrying")
	}
	if e != nil {
		return errors.New("SMTP test failed; inspect mail delivery audit")
	}
	return json.NewEncoder(os.Stdout).Encode(map[string]any{"to": *to, "smtp_accepted": true, "inbox_receipt": "requires recipient verification"})
}
