package service

// Backups contain data, never executable SQL. Only archives issued by this
// installation, with exactly the current schema and encryption keys, restore.
import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/mail"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yeka/zip"

	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	appmail "ta-payment-back/internal/mail"
)

const BackupMaxZipBytes = 18 << 20 // leaves room for MIME/base64 in a 25 MB email
const backupMaxDataBytes = 128 << 20
const backupLockID int64 = 7461706261636

type DatabaseBackupService struct {
	c       *Container
	Access  sync.RWMutex
	restore sync.Mutex
	// Dedicated transport: the normal mail observer writes audit_logs on another
	// connection and would deadlock while restore owns the table locks. The
	// accepted delivery is recorded in the restore transaction instead.
	mailer *appmail.Mailer
}

type BackupMetadata struct {
	Format       string         `json:"format"`
	ID           string         `json:"id"`
	CreatedAt    time.Time      `json:"created_at"`
	CreatedBy    string         `json:"created_by"`
	CreatorID    string         `json:"creator_id"`
	CreatorEmail string         `json:"creator_email"`
	SourceHost   string         `json:"source_host"`
	SourceURL    string         `json:"source_url"`
	ClientIP     string         `json:"client_ip"`
	ClientAgent  string         `json:"client_agent"`
	Schema       string         `json:"schema"`
	DataSHA256   string         `json:"data_sha256"`
	DataBytes    int            `json:"data_bytes"`
	LogDays      int            `json:"log_days"`
	Reason       string         `json:"reason"`
	TableRows    map[string]int `json:"table_rows"`
}

type backupManifest struct {
	Metadata  BackupMetadata `json:"metadata"`
	Signature string         `json:"signature"`
}

type backupTable struct {
	Name    string            `json:"name"`
	Columns []string          `json:"columns"`
	Rows    []json.RawMessage `json:"rows"`
}

type backupSchemaTable struct {
	Name    string
	Columns []string
}

// These are credentials, delivery queues, or transient locks, not business
// records. Their tables are present but empty in backups and after restore.
var backupEmptyTables = map[string]bool{
	"sessions": true, "mfa_challenges": true, "mfa_recovery_codes": true,
	"notification_outbox": true, "support_problem_report_email": true,
	"support_file_gc": true, "support_rate_buckets": true,
	"support_presence": true, "support_delivery": true,
	"edit_commands": true, "edit_resource_versions": true,
	"document_progress_share_links": true, "audit_archives": true,
}

var backupLogTimes = map[string]string{
	"audit_logs": "at", "tdbm_sync_log": "created_at",
	"holiday_remind_log": "sent_at", "support_activity": "at",
}

func (s *DatabaseBackupService) ready() error {
	if s == nil || s.c == nil || s.mailer == nil || !s.mailer.Enabled() {
		return &UserError{Status: 503, Msg: "ต้องตั้งค่าเซิร์ฟเวอร์อีเมลก่อนสำรองหรือกู้คืนข้อมูล"}
	}
	if s.c.Cfg.IsDemoSlot || s.c.Cfg.PIIEncKey == "" || s.c.Cfg.TOTPEncKey == "" {
		return Forbidden("ไม่สามารถสำรองหรือกู้คืนข้อมูลในสภาพแวดล้อมนี้")
	}
	return nil
}

// HMAC uses a domain-separated installation key; neither keys nor passwords
// are stored in metadata, audit events, API responses, or temporary files.
func (s *DatabaseBackupService) sign(m BackupMetadata) string {
	key := sha256.Sum256([]byte("ta-payment-backup-v1\x00" + s.c.Cfg.PIIEncKey + "\x00" + s.c.Cfg.TOTPEncKey + "\x00" + s.c.Cfg.TADocsEncKey))
	h := hmac.New(sha256.New, key[:])
	b, _ := json.Marshal(m)
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil))
}

func (s *DatabaseBackupService) recipient(ctx context.Context, q querier, actor uuid.UUID) (string, string, error) {
	var email, name string
	err := q.QueryRow(ctx, `SELECT email, trim(first_name || ' ' || last_name) FROM users
 WHERE id=$1 AND is_active AND deleted_at IS NULL
 AND EXISTS(SELECT 1 FROM user_roles WHERE user_id=$1 AND role IN ('admin','staff'))`, actor).Scan(&email, &name)
	if err != nil {
		return "", "", Forbidden("บัญชีนี้ไม่มีสิทธิ์สำรองหรือกู้คืนข้อมูล")
	}
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email {
		return "", "", Invalid("อีเมลของบัญชีไม่ถูกต้อง กรุณาแก้ไขก่อนดำเนินการ")
	}
	return email, name, nil
}

type backupQuerier interface {
	querier
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

func backupSchema(ctx context.Context, q backupQuerier) ([]backupSchemaTable, string, error) {
	rows, err := q.Query(ctx, `SELECT c.relname, a.attname, format_type(a.atttypid,a.atttypmod),
 a.attnotnull, a.attidentity::text, a.attgenerated::text,
 coalesce(pg_get_expr(d.adbin,d.adrelid),'')
 FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
 JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum>0 AND NOT a.attisdropped
 LEFT JOIN pg_attrdef d ON d.adrelid=c.oid AND d.adnum=a.attnum
 WHERE n.nspname='public' AND c.relkind='r' AND c.relname<>'schema_migrations'
 ORDER BY c.relname,a.attnum`)
	if err != nil {
		return nil, "", err
	}
	var tables []backupSchemaTable
	hash := sha256.New()
	for rows.Next() {
		var name, col, typ, identity, generated, def string
		var notnull bool
		if err = rows.Scan(&name, &col, &typ, &notnull, &identity, &generated, &def); err != nil {
			rows.Close()
			return nil, "", err
		}
		fmt.Fprintf(hash, "%q %q %q %t %q %q %q\n", name, col, typ, notnull, identity, generated, def)
		if len(tables) == 0 || tables[len(tables)-1].Name != name {
			tables = append(tables, backupSchemaTable{Name: name})
		}
		if generated == "" {
			tables[len(tables)-1].Columns = append(tables[len(tables)-1].Columns, col)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, "", err
	}
	rows, err = q.Query(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, "", err
	}
	for rows.Next() {
		var v string
		if err = rows.Scan(&v); err != nil {
			rows.Close()
			return nil, "", err
		}
		fmt.Fprintf(hash, "migration:%q\n", v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, "", err
	}
	rows, err = q.Query(ctx, `SELECT t.relname,c.conname,pg_get_constraintdef(c.oid)
 FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid
 JOIN pg_namespace n ON n.oid=t.relnamespace
 WHERE n.nspname='public' ORDER BY t.relname,c.conname`)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var table, name, def string
		if err = rows.Scan(&table, &name, &def); err != nil {
			return nil, "", err
		}
		fmt.Fprintf(hash, "constraint:%q %q %q\n", table, name, def)
	}
	return tables, hex.EncodeToString(hash.Sum(nil)), rows.Err()
}

func backupIdent(name string) string { return pgx.Identifier{"public", name}.Sanitize() }

func (s *DatabaseBackupService) snapshot(ctx context.Context, tx pgx.Tx, actor uuid.UUID, ip, agent, reason string) (BackupMetadata, []byte, error) {
	m := BackupMetadata{Format: "ta-payment/database-v1", ID: uuid.NewString(), CreatedAt: time.Now().UTC(), CreatorID: actor.String(),
		ClientIP: ip, ClientAgent: agent, SourceURL: config.PrimaryBaseURL(s.c.Cfg.AppBaseURL), LogDays: 3, Reason: reason, TableRows: map[string]int{}}
	m.SourceHost, _ = os.Hostname()
	var err error
	m.CreatorEmail, m.CreatedBy, err = s.recipient(ctx, tx, actor)
	if err != nil {
		return m, nil, err
	}
	tables, schema, err := backupSchema(ctx, tx)
	if err != nil {
		return m, nil, err
	}
	m.Schema = schema
	var data []backupTable
	total := 0
	for _, t := range tables {
		out := backupTable{Name: t.Name, Columns: t.Columns, Rows: []json.RawMessage{}}
		if !backupEmptyTables[t.Name] {
			stmt := "SELECT to_jsonb(t) FROM " + backupIdent(t.Name) + " t"
			var args []any
			if col, ok := backupLogTimes[t.Name]; ok {
				stmt += " WHERE " + pgx.Identifier{col}.Sanitize() + ">=$1"
				args = append(args, m.CreatedAt.Add(-72*time.Hour))
			}
			rows, err := tx.Query(ctx, stmt, args...)
			if err != nil {
				return m, nil, err
			}
			for rows.Next() {
				var b []byte
				if err = rows.Scan(&b); err != nil {
					rows.Close()
					return m, nil, err
				}
				total += len(b)
				if total > backupMaxDataBytes {
					rows.Close()
					return m, nil, Invalid("ฐานข้อมูลมีขนาดเกินขีดจำกัดสำรองข้อมูลทางอีเมล")
				}
				out.Rows = append(out.Rows, json.RawMessage(b))
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return m, nil, err
			}
		}
		m.TableRows[t.Name] = len(out.Rows)
		data = append(data, out)
	}
	b, err := json.Marshal(data)
	if err != nil {
		return m, nil, err
	}
	if len(b) > backupMaxDataBytes {
		return m, nil, Invalid("ข้อมูลสำรองมีขนาดเกินขีดจำกัด")
	}
	m.DataBytes = len(b)
	digest := sha256.Sum256(b)
	m.DataSHA256 = hex.EncodeToString(digest[:])
	return m, b, nil
}

func (s *DatabaseBackupService) archive(m BackupMetadata, data []byte) ([]byte, string, error) {
	secret := make([]byte, 24)
	if _, err := rand.Read(secret); err != nil {
		return nil, "", err
	}
	password := base64.RawURLEncoding.EncodeToString(secret)
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, err := w.Create("manifest.json")
	if err != nil {
		return nil, "", err
	}
	if err = json.NewEncoder(f).Encode(backupManifest{Metadata: m, Signature: s.sign(m)}); err != nil {
		return nil, "", err
	}
	f, err = w.Encrypt("database.json", password, zip.AES256Encryption)
	if err != nil {
		return nil, "", err
	}
	if _, err = f.Write(data); err != nil {
		return nil, "", err
	}
	if err = w.Close(); err != nil {
		return nil, "", err
	}
	if buf.Len() > BackupMaxZipBytes {
		return nil, "", Invalid("ไฟล์ ZIP ใหญ่เกิน 18 MiB จึงไม่สามารถส่งแนบอีเมลได้")
	}
	return buf.Bytes(), password, nil
}

func (s *DatabaseBackupService) send(ctx context.Context, m BackupMetadata, data []byte, password, to string) error {
	text := fmt.Sprintf("สำรองข้อมูลระบบ TA Payment\nประเภท: %s\nสร้างเมื่อ: %s\nสร้างโดย: %s (%s)\nเครื่องเซิร์ฟเวอร์: %s\nระบบ: %s\nIP ผู้ดำเนินการ: %s\nเบราว์เซอร์: %s\nข้อมูล: %d bytes / ZIP: %d bytes\nLog: 3 วันล่าสุด (ข้อมูลเบิกจ่ายเก็บครบ)\nรหัส ZIP: %s\n\nไฟล์นี้มีเฉพาะฐานข้อมูล ไม่รวมไฟล์แนบ เอกสาร หรือการตั้งค่าเซิร์ฟเวอร์\nเก็บอีเมลและรหัสนี้เป็นความลับ ใช้กู้คืนกับระบบเดิมและรุ่นฐานข้อมูลเดียวกัน\n", m.Reason, m.CreatedAt.Format(time.RFC3339), m.CreatedBy, m.CreatorEmail, m.SourceHost, m.SourceURL, m.ClientIP, m.ClientAgent, m.DataBytes, len(data), password)
	return s.mailer.SendMessageContext(ctx, appmail.Message{To: to, Subject: "[TA Payment] สำรองข้อมูล " + m.CreatedAt.Format("2006-01-02 15:04 UTC"), Text: text, HTML: "<pre>" + html.EscapeString(text) + "</pre>", Attachments: []appmail.Attachment{{Name: "ta-payment-" + m.ID + ".zip", ContentType: "application/zip", Data: data}}})
}

func backupTx(ctx context.Context, c *Container, restore bool) (pgx.Tx, error) {
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	if restore {
		opts = pgx.TxOptions{}
	}
	tx, err := c.Pool.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	var locked bool
	err = tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, backupLockID).Scan(&locked)
	if err != nil || !locked {
		tx.Rollback(ctx)
		if err != nil {
			return nil, err
		}
		return nil, &UserError{Status: 409, Msg: "มีการสำรองหรือกู้คืนข้อมูลอยู่ กรุณารอให้เสร็จก่อน"}
	}
	return tx, nil
}

func (s *DatabaseBackupService) Export(ctx context.Context, actor uuid.UUID, code, ip, agent string) (*BackupMetadata, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if err := s.c.MFA.VerifyStepUp(ctx, actor, code); err != nil {
		return nil, err
	}
	tx, err := backupTx(ctx, s.c, false)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())
	m, b, err := s.snapshot(ctx, tx, actor, ip, agent, "เจ้าหน้าที่สำรองข้อมูล")
	if err != nil {
		return nil, err
	}
	zipData, password, err := s.archive(m, b)
	if err != nil {
		return nil, err
	}
	if err = s.send(ctx, m, zipData, password, m.CreatorEmail); err != nil {
		return nil, &UserError{Status: 502, Msg: "ส่งอีเมลสำรองข้อมูลไม่สำเร็จ กรุณาลองใหม่"}
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	if err = s.c.Auditor.Log(ctx, audit.Entry{ActorID: &actor, Action: "database.backup", Entity: "database", EntityID: m.ID, After: m, Note: "SMTP accepted; " + m.CreatorEmail}); err != nil {
		return nil, err
	}
	return &m, nil
}

func (s *DatabaseBackupService) readArchive(data []byte) (BackupMetadata, *zip.File, error) {
	var empty BackupMetadata
	bad := Invalid("ไฟล์สำรองไม่ถูกต้อง ไม่ได้สร้างจากระบบนี้ หรือข้อมูลในไฟล์ถูกเปลี่ยนแปลง")
	if len(data) == 0 || len(data) > BackupMaxZipBytes {
		return empty, nil, bad
	}
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(r.File) != 2 {
		return empty, nil, bad
	}
	var mf, db *zip.File
	for _, f := range r.File {
		switch f.Name {
		case "manifest.json":
			if mf != nil {
				return empty, nil, bad
			}
			mf = f
		case "database.json":
			if db != nil {
				return empty, nil, bad
			}
			db = f
		default:
			return empty, nil, bad
		}
	}
	if mf == nil || db == nil || mf.IsEncrypted() || !db.IsEncrypted() || mf.UncompressedSize64 > 65536 || db.UncompressedSize64 > backupMaxDataBytes {
		return empty, nil, bad
	}
	f, err := mf.Open()
	if err != nil {
		return empty, nil, bad
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(b) > 65536 {
		return empty, nil, bad
	}
	var manifest backupManifest
	if json.Unmarshal(b, &manifest) != nil {
		return empty, nil, bad
	}
	m := manifest.Metadata
	if m.Format != "ta-payment/database-v1" || m.LogDays != 3 || m.DataBytes < 1 || m.DataBytes > backupMaxDataBytes || m.CreatedAt.IsZero() || m.SourceURL != config.PrimaryBaseURL(s.c.Cfg.AppBaseURL) || !hmac.Equal([]byte(manifest.Signature), []byte(s.sign(m))) {
		return empty, nil, bad
	}
	return m, db, nil
}

func (s *DatabaseBackupService) Preview(ctx context.Context, actor uuid.UUID, data []byte) (*BackupMetadata, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if _, _, err := s.recipient(ctx, s.c.Pool, actor); err != nil {
		return nil, err
	}
	if err := s.scanArchive(ctx, actor, data); err != nil {
		return nil, err
	}
	m, _, err := s.readArchive(data)
	if err != nil {
		return nil, err
	}
	_, schema, err := backupSchema(ctx, s.c.Pool)
	if err != nil {
		return nil, err
	}
	if m.Schema != schema {
		return nil, Invalid("รุ่นฐานข้อมูลในไฟล์ไม่ตรงกับระบบปัจจุบัน ไม่สามารถกู้คืนได้")
	}
	return &m, nil
}

func (s *DatabaseBackupService) scanArchive(ctx context.Context, actor uuid.UUID, data []byte) error {
	if len(data) == 0 || len(data) > BackupMaxZipBytes {
		return Invalid("ไฟล์ ZIP ต้องมีขนาดไม่เกิน 18 MiB")
	}
	return s.c.ScanRequiredUpload(ctx, actor, "database_backup_zip", "backup.zip", data)
}

func readBackupPayload(f *zip.File, password string, m BackupMetadata) ([]byte, error) {
	bad := Invalid("รหัส ZIP ไม่ถูกต้อง หรือข้อมูลสำรองไม่สมบูรณ์")
	f.SetPassword(password)
	r, err := f.Open()
	if err != nil {
		return nil, bad
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, backupMaxDataBytes+1))
	if err != nil || len(b) != m.DataBytes || len(b) > backupMaxDataBytes {
		return nil, bad
	}
	digest := sha256.Sum256(b)
	if hex.EncodeToString(digest[:]) != m.DataSHA256 {
		return nil, bad
	}
	return b, nil
}

func decodeBackupData(f *zip.File, password string, m BackupMetadata) ([]backupTable, error) {
	b, err := readBackupPayload(f, password, m)
	if err != nil {
		return nil, err
	}
	var tables []backupTable
	if json.Unmarshal(b, &tables) != nil {
		return nil, Invalid("รหัส ZIP ไม่ถูกต้อง หรือข้อมูลสำรองไม่สมบูรณ์")
	}
	return tables, nil
}

func (s *DatabaseBackupService) Restore(ctx context.Context, actor uuid.UUID, data []byte, password, code, expectedID, ip, agent string) (*BackupMetadata, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	if !s.restore.TryLock() {
		return nil, Conflict("มีการกู้คืนข้อมูลอยู่ กรุณารอให้เสร็จก่อน")
	}
	defer s.restore.Unlock()
	if err := s.c.MFA.VerifyStepUp(ctx, actor, code); err != nil {
		return nil, err
	}
	if err := s.scanArchive(ctx, actor, data); err != nil {
		return nil, err
	}
	m, f, err := s.readArchive(data)
	if err != nil {
		return nil, err
	}
	if m.ID != expectedID {
		return nil, Invalid("ไฟล์เปลี่ยนไปจากที่ตรวจสอบ กรุณาเลือกไฟล์ใหม่")
	}
	payload, err := readBackupPayload(f, password, m)
	if err != nil {
		return nil, err
	}
	if err := s.c.ScanRequiredUpload(ctx, actor, "database_backup_payload", "database.json", payload); err != nil {
		return nil, err
	}
	var tables []backupTable
	if json.Unmarshal(payload, &tables) != nil {
		return nil, Invalid("ข้อมูลสำรองไม่ถูกต้อง")
	}
	s.Access.Lock()
	defer s.Access.Unlock()
	tx, err := backupTx(ctx, s.c, true)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.Background())
	if _, err = tx.Exec(ctx, `SET LOCAL lock_timeout='10s'; SET LOCAL statement_timeout='120s'`); err != nil {
		return nil, err
	}
	schemaTables, schema, err := backupSchema(ctx, tx)
	if err != nil {
		return nil, err
	}
	if m.Schema != schema || len(tables) != len(schemaTables) {
		return nil, Invalid("โครงสร้างฐานข้อมูลไม่ตรงกับไฟล์สำรอง")
	}
	names := make([]string, len(schemaTables))
	for i, t := range schemaTables {
		names[i] = backupIdent(t.Name)
		if tables[i].Name != t.Name || strings.Join(tables[i].Columns, "\x00") != strings.Join(t.Columns, "\x00") || len(tables[i].Rows) != m.TableRows[t.Name] {
			return nil, Invalid("โครงสร้างข้อมูลสำรองไม่ถูกต้อง")
		}
	}
	// Lock every application table before taking the safety snapshot; no write
	// can slip between that snapshot and replacement. Locks last through commit.
	if _, err = tx.Exec(ctx, "LOCK TABLE "+strings.Join(names, ",")+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		return nil, err
	}
	// Privilege failure occurs before sending mail or touching application data.
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=replica`); err != nil {
		return nil, &UserError{Status: 503, Msg: "บัญชีฐานข้อมูลยังไม่ได้รับสิทธิ์กู้คืน กรุณาติดต่อผู้ดูแลระบบ"}
	}
	current, b, err := s.snapshot(ctx, tx, actor, ip, agent, "สำรองอัตโนมัติก่อนกู้คืน "+m.ID)
	if err != nil {
		return nil, err
	}
	if current.Schema != m.Schema {
		return nil, Conflict("โครงสร้างฐานข้อมูลเปลี่ยนระหว่างดำเนินการ กรุณาตรวจสอบไฟล์อีกครั้ง")
	}
	zipData, safetyPassword, err := s.archive(current, b)
	if err != nil {
		return nil, err
	}
	if err = s.send(ctx, current, zipData, safetyPassword, current.CreatorEmail); err != nil {
		return nil, &UserError{Status: 502, Msg: "ส่งอีเมลสำรองข้อมูลปัจจุบันไม่สำเร็จ ระบบจึงยกเลิกการกู้คืนและยังไม่ได้เปลี่ยนข้อมูล"}
	}
	if err = restoreBackupTables(ctx, tx, tables); err != nil {
		return nil, err
	}
	if err = validateBackupForeignKeys(ctx, tx); err != nil {
		return nil, err
	}
	// Do not roll anti-replay counters back to the backup's TOTP window.
	if _, err = tx.Exec(ctx, `UPDATE users SET totp_last_step=GREATEST(coalesce(totp_last_step,0),floor(extract(epoch from clock_timestamp())/30)::bigint) WHERE totp_enabled_at IS NOT NULL`); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, `SET LOCAL session_replication_role=origin`); err != nil {
		return nil, err
	}
	// The actor may not exist in the old backup. Keep identity in the signed
	// metadata and note rather than manufacturing a user or violating the FK.
	var actorExists bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=$1)`, actor).Scan(&actorExists); err != nil {
		return nil, err
	}
	var auditActor *uuid.UUID
	if actorExists {
		auditActor = &actor
	}
	if err = s.c.Auditor.LogTx(ctx, tx, audit.Entry{ActorID: auditActor, Action: "database.restore", Entity: "database", EntityID: m.ID, After: m, Note: "restored by " + actor.String() + " " + current.CreatorEmail + "; safety backup " + current.ID + "; SMTP accepted"}); err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &current, nil
}

// Replica mode skips FK triggers. Explicit validation before commit prevents
// filtered logs or any unexpected reference from leaving orphaned data.
func validateBackupForeignKeys(ctx context.Context, tx pgx.Tx) error {
	rows, err := tx.Query(ctx, `SELECT c.oid::text,t.relname,pg_get_constraintdef(c.oid)
 FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid
 JOIN pg_namespace n ON n.oid=t.relnamespace
 WHERE c.contype='f' AND n.nspname='public' ORDER BY c.oid`)
	if err != nil {
		return err
	}
	type fk struct{ id, table, def string }
	var keys []fk
	for rows.Next() {
		var k fk
		if err = rows.Scan(&k.id, &k.table, &k.def); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, k)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, k := range keys {
		name := pgx.Identifier{"backup_validate_" + k.id}.Sanitize()
		prefix := "ALTER TABLE " + backupIdent(k.table)
		if _, err = tx.Exec(ctx, prefix+" ADD CONSTRAINT "+name+" "+strings.TrimSuffix(k.def, " NOT VALID")+" NOT VALID"); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, prefix+" VALIDATE CONSTRAINT "+name); err != nil {
			return fmt.Errorf("restore references %s: %w", k.table, err)
		}
		if _, err = tx.Exec(ctx, prefix+" DROP CONSTRAINT "+name); err != nil {
			return err
		}
	}
	return nil
}

func restoreBackupTables(ctx context.Context, tx pgx.Tx, tables []backupTable) error {
	names := make([]string, len(tables))
	for i, t := range tables {
		names[i] = backupIdent(t.Name)
	}
	if _, err := tx.Exec(ctx, "TRUNCATE TABLE "+strings.Join(names, ",")); err != nil {
		return err
	}
	for _, t := range tables {
		if backupEmptyTables[t.Name] || len(t.Rows) == 0 {
			continue
		}
		cols := make([]string, len(t.Columns))
		for i, c := range t.Columns {
			cols[i] = pgx.Identifier{c}.Sanitize()
		}
		// Batch INSERTs are typed by PostgreSQL itself; uploaded bytes never
		// become SQL. Replica mode avoids business triggers firing during replay.
		for start := 0; start < len(t.Rows); start += 200 {
			end := start + 200
			if end > len(t.Rows) {
				end = len(t.Rows)
			}
			b, err := json.Marshal(t.Rows[start:end])
			if err != nil {
				return err
			}
			stmt := "INSERT INTO " + backupIdent(t.Name) + " (" + strings.Join(cols, ",") + ") OVERRIDING SYSTEM VALUE SELECT " + strings.Join(cols, ",") + " FROM jsonb_populate_recordset(NULL::" + backupIdent(t.Name) + ",$1::jsonb)"
			if _, err = tx.Exec(ctx, stmt, string(b)); err != nil {
				return fmt.Errorf("restore table %s: %w", t.Name, err)
			}
		}
	}
	// SERIAL/IDENTITY counters use transactional ALTER SEQUENCE, not setval
	// (setval survives a rollback and can corrupt the still-live database).
	rows, err := tx.Query(ctx, `SELECT c.relname,a.attname,ns.nspname,s.relname
 FROM pg_class s JOIN pg_namespace ns ON ns.oid=s.relnamespace
 JOIN pg_depend d ON d.objid=s.oid AND d.deptype IN ('a','i')
 JOIN pg_class c ON c.oid=d.refobjid JOIN pg_namespace nc ON nc.oid=c.relnamespace
 JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=d.refobjsubid
 WHERE s.relkind='S' AND nc.nspname='public' AND c.relname<>'schema_migrations'`)
	if err != nil {
		return err
	}
	type seq struct{ table, col, ns, name string }
	var seqs []seq
	for rows.Next() {
		var s seq
		if err = rows.Scan(&s.table, &s.col, &s.ns, &s.name); err != nil {
			rows.Close()
			return err
		}
		seqs = append(seqs, s)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	for _, s := range seqs {
		var next int64
		if err = tx.QueryRow(ctx, "SELECT coalesce(max("+pgx.Identifier{s.col}.Sanitize()+"),0)+1 FROM "+backupIdent(s.table)).Scan(&next); err != nil {
			return err
		}
		if _, err = tx.Exec(ctx, fmt.Sprintf("ALTER SEQUENCE %s RESTART WITH %d", pgx.Identifier{s.ns, s.name}.Sanitize(), next)); err != nil {
			return err
		}
	}
	return nil
}
