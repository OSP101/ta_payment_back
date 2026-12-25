package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yeka/zip"
	"ta-payment-back/internal/antivirus"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	appmail "ta-payment-back/internal/mail"
)

func backupTestService(t *testing.T, f *fixture, port int) *DatabaseBackupService {
	t.Helper()
	cfg := config.Config{AppBaseURL: "https://backup.test", PIIEncKey: "test-pii", TOTPEncKey: "test-totp", SMTPHost: "127.0.0.1", SMTPPort: port, SMTPEncryption: "none", MailFrom: "backup@example.test"}
	c := &Container{Pool: f.Pool, Cfg: cfg, MFA: newTestMFAService(t, f.Pool), Auditor: audit.New(f.Pool), AV: &fakeScanner{enabled: true}}
	return &DatabaseBackupService{c: c, mailer: appmail.New(cfg)}
}

type backupRecordingScanner struct {
	bodies [][]byte
	failAt int
	err    error
}

func (s *backupRecordingScanner) Enabled() bool { return true }
func (s *backupRecordingScanner) Scan(_ context.Context, r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.bodies = append(s.bodies, b)
	if len(s.bodies) == s.failAt {
		return s.err
	}
	return nil
}

func TestDatabaseBackupAntivirusRejectsBeforePreviewOrRestore(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	port, messages := backupSMTP(t, false)
	s := backupTestService(t, f, port)
	ctx := context.Background()
	tx, err := backupTx(ctx, s.c, false)
	if err != nil {
		t.Fatal(err)
	}
	m, payload, err := s.snapshot(ctx, tx, f.StaffID, "", "", "antivirus test")
	tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	archive, password, err := s.archive(m, payload)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET first_name='preserve-during-scan' WHERE id=$1`, f.TAID)
	for _, tc := range []struct {
		name    string
		at      int
		scanErr error
		status  int
	}{
		{"infected-zip", 1, &antivirus.ErrInfected{Signature: "Test-Signature"}, 422},
		{"zip-scanner-down", 1, errors.New("scanner unavailable"), 503},
		{"infected-decrypted-payload", 2, &antivirus.ErrInfected{Signature: "Payload-Test-Signature"}, 422},
		{"payload-scanner-down", 2, errors.New("scanner unavailable"), 503},
		{"not-configured", 0, nil, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scanner := &backupRecordingScanner{failAt: tc.at, err: tc.scanErr}
			if tc.at == 0 {
				s.c.AV = antivirus.Disabled{}
			} else {
				s.c.AV = scanner
			}
			if tc.at < 2 {
				preview, err := s.Preview(ctx, f.StaffID, archive)
				var ue *UserError
				if preview != nil || !errors.As(err, &ue) || ue.Status != tc.status {
					t.Fatalf("preview not rejected: %v %v", preview, err)
				}
				scanner.bodies = nil
			}
			code := setTestTOTP(t, s.c.MFA, f.StaffID)
			result, err := s.Restore(ctx, f.StaffID, archive, password, code, m.ID, "", "")
			var ue *UserError
			if result != nil || !errors.As(err, &ue) || ue.Status != tc.status {
				t.Fatalf("restore not rejected: %v %v", result, err)
			}
			if len(scanner.bodies) != tc.at {
				t.Fatalf("scan count=%d want=%d", len(scanner.bodies), tc.at)
			}
			if tc.at > 0 && !bytes.Equal(scanner.bodies[0], archive) {
				t.Fatal("did not scan actual uploaded ZIP")
			}
			if tc.at == 2 && !bytes.Equal(scanner.bodies[1], payload) {
				t.Fatal("did not scan actual decrypted payload")
			}
			var name string
			if err = f.Pool.QueryRow(ctx, `SELECT first_name FROM users WHERE id=$1`, f.TAID).Scan(&name); err != nil || name != "preserve-during-scan" {
				t.Fatalf("scan rejection changed database: %q %v", name, err)
			}
			select {
			case <-messages:
				t.Fatal("sent safety email despite rejected scan")
			default:
			}
		})
	}
	var count int
	if err = f.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action IN ('upload.infected','upload.scan_failed')`).Scan(&count); err != nil || count != 8 {
		t.Fatalf("missing rejection audit events: %d %v", count, err)
	}
	s.c.AV = &backupRecordingScanner{}
	if _, err = s.Preview(ctx, f.StaffID, archive); err != nil {
		t.Fatalf("clean ZIP rejected: %v", err)
	}
	code := setTestTOTP(t, s.c.MFA, f.StaffID)
	s.c.AV = &backupRecordingScanner{}
	if _, err = s.Restore(ctx, f.StaffID, archive, password, code, m.ID, "", ""); err != nil {
		t.Fatalf("clean backup rejected: %v", err)
	}
	sc := s.c.AV.(*backupRecordingScanner)
	if len(sc.bodies) != 2 || !bytes.Equal(sc.bodies[0], archive) || !bytes.Equal(sc.bodies[1], payload) {
		t.Fatal("clean restore skipped one of the scans")
	}
}

func TestDatabaseBackupLiveEncryptedArchiveScan(t *testing.T) {
	addr := os.Getenv("CLAMAV_ADDR")
	if addr == "" {
		t.Skip("set CLAMAV_ADDR for live encrypted backup scan")
	}
	f := newFixture(t, fixtureOpts{})
	port, _ := backupSMTP(t, false)
	s := backupTestService(t, f, port)
	s.c.AV = antivirus.New(addr, 30*time.Second)
	ctx := context.Background()
	tx, err := backupTx(ctx, s.c, false)
	if err != nil {
		t.Fatal(err)
	}
	m, payload, err := s.snapshot(ctx, tx, f.StaffID, "", "", "live scanner test")
	tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	archive, password, err := s.archive(m, payload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Preview(ctx, f.StaffID, archive); err != nil {
		t.Fatal(err)
	}
	code := setTestTOTP(t, s.c.MFA, f.StaffID)
	if _, err = s.Restore(ctx, f.StaffID, archive, password, code, m.ID, "", ""); err != nil {
		t.Fatal(err)
	}
}

func backupSMTP(t *testing.T, reject bool) (int, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	got := make(chan string, 10)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				conn.SetDeadline(time.Now().Add(10 * time.Second))
				r := bufio.NewReader(conn)
				w := func(s string) { io.WriteString(conn, s+"\r\n") }
				w("220 test ESMTP")
				for {
					line, err := r.ReadString('\n')
					if err != nil {
						return
					}
					cmd := strings.ToUpper(strings.TrimSpace(line))
					switch {
					case strings.HasPrefix(cmd, "EHLO"):
						w("250 test")
					case strings.HasPrefix(cmd, "MAIL FROM"), strings.HasPrefix(cmd, "RCPT TO"):
						w("250 ok")
					case cmd == "DATA":
						if reject {
							w("554 storage unavailable")
							continue
						}
						w("354 send")
						var b strings.Builder
						for {
							line, err = r.ReadString('\n')
							if err != nil {
								return
							}
							if line == ".\r\n" {
								break
							}
							b.WriteString(strings.TrimPrefix(line, "."))
						}
						got <- b.String()
						w("250 accepted")
					case cmd == "QUIT":
						w("221 bye")
						return
					default:
						w("250 ok")
					}
				}
			}()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, got
}

func readBackupMail(t *testing.T, ch <-chan string) ([]byte, string, string) {
	t.Helper()
	var raw string
	select {
	case raw = <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("no backup email")
	}
	m, err := mail.ReadMessage(strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	var archive []byte
	var text string
	var readParts func(string, io.Reader)
	readParts = func(contentType string, r io.Reader) {
		typ, params, err := mime.ParseMediaType(contentType)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(typ, "multipart/") {
			mr := multipart.NewReader(r, params["boundary"])
			for {
				p, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				var body io.Reader = p
				if p.Header.Get("Content-Transfer-Encoding") == "base64" {
					body = base64.NewDecoder(base64.StdEncoding, p)
				}
				readParts(p.Header.Get("Content-Type"), body)
			}
			return
		}
		b, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		if typ == "application/zip" {
			archive = b
		}
		if typ == "text/plain" {
			text = string(b)
		}
	}
	var body io.Reader = m.Body
	if m.Header.Get("Content-Transfer-Encoding") == "quoted-printable" {
		body = quotedprintable.NewReader(body)
	}
	readParts(m.Header.Get("Content-Type"), body)
	var password string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "รหัส ZIP: ") {
			password = strings.TrimSpace(strings.TrimPrefix(line, "รหัส ZIP: "))
		}
	}
	if len(archive) == 0 || password == "" {
		t.Fatal("mail missing archive or password")
	}
	return archive, password, m.Header.Get("To")
}

func TestDatabaseBackupArchiveValidation(t *testing.T) {
	s := &DatabaseBackupService{c: &Container{Cfg: config.Config{AppBaseURL: "https://backup.test", PIIEncKey: "test-pii", TOTPEncKey: "test-totp"}}}
	b := []byte(`[]`)
	digest := sha256.Sum256(b)
	m := BackupMetadata{Format: "ta-payment/database-v1", ID: uuid.NewString(), CreatedAt: time.Now(), SourceURL: "https://backup.test", DataBytes: len(b), DataSHA256: hex.EncodeToString(digest[:]), LogDays: 3}
	archive, password, err := s.archive(m, b)
	if err != nil {
		t.Fatal(err)
	}
	meta, f, err := s.readArchive(archive)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = decodeBackupData(f, password, meta); err != nil {
		t.Fatal(err)
	}
	_, f, _ = s.readArchive(archive)
	if _, err = decodeBackupData(f, "incorrect password", meta); err == nil {
		t.Fatal("accepted incorrect password")
	}
	s.c.Cfg.TOTPEncKey = "another-installation"
	if _, _, err = s.readArchive(archive); err == nil {
		t.Fatal("accepted another installation")
	}
	s.c.Cfg.TOTPEncKey = "test-totp"
	if _, _, err = s.readArchive([]byte("not zip")); err == nil {
		t.Fatal("accepted non-zip")
	}
	// Additional paths are rejected; nothing is ever extracted to the filesystem.
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	w.Create("../database.json")
	w.Close()
	if _, _, err = s.readArchive(buf.Bytes()); err == nil {
		t.Fatal("accepted unexpected entries")
	}
}

func TestDatabaseBackupRoundTripAndSafetyCopy(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	f.mustUpsert(f.entry(day(2), "09:00", "10:00", 1))
	port, messages := backupSMTP(t, false)
	s := backupTestService(t, f, port)
	ctx := context.Background()
	f.exec(`INSERT INTO audit_logs(at,action,entity) VALUES(now()-interval '4 days','test.old','test'),(now()-interval '1 day','test.recent','test')`)
	code := setTestTOTP(t, s.c.MFA, f.StaffID)
	m, err := s.Export(ctx, f.StaffID, code, "192.0.2.10", "Backup test browser")
	if err != nil {
		t.Fatal(err)
	}
	archive, password, to := readBackupMail(t, messages)
	if !strings.Contains(to, m.CreatorEmail) {
		t.Fatal("email not addressed to actor")
	}
	preview, err := s.Preview(ctx, f.StaffID, archive)
	if err != nil {
		t.Fatal(err)
	}
	if preview.ID != m.ID || preview.ClientIP != "192.0.2.10" || preview.TableRows["work_logs"] != 1 {
		t.Fatalf("incorrect preview: %+v", preview)
	}
	_, z, _ := s.readArchive(archive)
	tables, err := decodeBackupData(z, password, *preview)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if table.Name == "audit_logs" {
			for _, row := range table.Rows {
				if bytes.Contains(row, []byte("test.old")) {
					t.Fatal("included logs older than 3 days")
				}
			}
		}
		if backupEmptyTables[table.Name] && len(table.Rows) != 0 {
			t.Fatalf("included ephemeral data %s", table.Name)
		}
	}
	f.exec(`UPDATE users SET first_name='changed-after-backup' WHERE id=$1`, f.TAID)
	code = setTestTOTP(t, s.c.MFA, f.StaffID)
	safety, err := s.Restore(ctx, f.StaffID, archive, password, code, m.ID, "192.0.2.20", "Restore test browser")
	if err != nil {
		t.Fatal(err)
	}
	safetyZip, safetyPassword, safetyTo := readBackupMail(t, messages)
	if !strings.Contains(safetyTo, m.CreatorEmail) {
		t.Fatal("safety email not addressed to restorer")
	}
	sm, sf, err := s.readArchive(safetyZip)
	if err != nil {
		t.Fatal(err)
	}
	st, err := decodeBackupData(sf, safetyPassword, sm)
	if err != nil {
		t.Fatal(err)
	}
	if sm.ID != safety.ID || sm.ID == m.ID {
		t.Fatal("wrong safety snapshot identity")
	}
	found := false
	for _, table := range st {
		if table.Name == "users" {
			for _, row := range table.Rows {
				found = found || bytes.Contains(row, []byte("changed-after-backup"))
			}
		}
	}
	if !found {
		t.Fatal("safety copy missing pre-restore state")
	}
	var first string
	if err = f.Pool.QueryRow(ctx, `SELECT first_name FROM users WHERE id=$1`, f.TAID).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if first == "changed-after-backup" {
		t.Fatal("data not restored")
	}
	var count int
	for _, table := range []string{"sessions", "mfa_challenges", "mfa_recovery_codes", "notification_outbox"} {
		if err = f.Pool.QueryRow(ctx, "SELECT count(*) FROM "+backupIdent(table)).Scan(&count); err != nil || count != 0 {
			t.Fatalf("%s not cleared: %d %v", table, count, err)
		}
	}
	if err = f.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_logs WHERE action='database.restore'`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("missing restore audit: %d %v", count, err)
	}
	// Sequence restart must permit new audit events without duplicate IDs.
	if err = s.c.Auditor.Log(ctx, audit.Entry{Action: "test.after", Entity: "test"}); err != nil {
		t.Fatal(err)
	}
	var role string
	if err = f.Pool.QueryRow(ctx, `SHOW session_replication_role`).Scan(&role); err != nil || role != "origin" {
		t.Fatalf("replica mode leaked: %s %v", role, err)
	}
}

func TestDatabaseBackupRestoreMailFailureLeavesData(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	port, _ := backupSMTP(t, true)
	s := backupTestService(t, f, port)
	ctx := context.Background()
	tx, err := backupTx(ctx, s.c, false)
	if err != nil {
		t.Fatal(err)
	}
	m, b, err := s.snapshot(ctx, tx, f.StaffID, "", "", "test")
	tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	archive, password, err := s.archive(m, b)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET first_name='keep-current' WHERE id=$1`, f.TAID)
	code := setTestTOTP(t, s.c.MFA, f.StaffID)
	if _, err = s.Restore(ctx, f.StaffID, archive, password, code, m.ID, "", ""); err == nil {
		t.Fatal("restore succeeded despite rejected mail")
	}
	var name string
	if err = f.Pool.QueryRow(ctx, `SELECT first_name FROM users WHERE id=$1`, f.TAID).Scan(&name); err != nil || name != "keep-current" {
		t.Fatalf("current data changed: %s %v", name, err)
	}
}

func TestDatabaseBackupInvalidReferencesRollback(t *testing.T) {
	f := newFixture(t, fixtureOpts{})
	port, _ := backupSMTP(t, false)
	s := backupTestService(t, f, port)
	ctx := context.Background()
	tx, err := backupTx(ctx, s.c, false)
	if err != nil {
		t.Fatal(err)
	}
	m, b, err := s.snapshot(ctx, tx, f.StaffID, "", "", "test")
	tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var tables []backupTable
	if err = json.Unmarshal(b, &tables); err != nil {
		t.Fatal(err)
	}
	// Simulate an internally produced inconsistent snapshot: the original TA
	// record is missing, while assignments still reference it.
	for i := range tables {
		if tables[i].Name == "users" {
			var kept []json.RawMessage
			for _, row := range tables[i].Rows {
				if !bytes.Contains(row, []byte(f.TAID.String())) {
					kept = append(kept, row)
				}
			}
			tables[i].Rows = kept
			m.TableRows["users"] = len(kept)
		}
	}
	b, err = json.Marshal(tables)
	if err != nil {
		t.Fatal(err)
	}
	m.DataBytes = len(b)
	hash := sha256.Sum256(b)
	m.DataSHA256 = hex.EncodeToString(hash[:])
	archive, password, err := s.archive(m, b)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE users SET first_name='keep-after-failure' WHERE id=$1`, f.TAID)
	code := setTestTOTP(t, s.c.MFA, f.StaffID)
	if _, err = s.Restore(ctx, f.StaffID, archive, password, code, m.ID, "", ""); err == nil {
		t.Fatal("accepted orphaned assignment")
	}
	var name string
	if err = f.Pool.QueryRow(ctx, `SELECT first_name FROM users WHERE id=$1`, f.TAID).Scan(&name); err != nil || name != "keep-after-failure" {
		t.Fatalf("rollback lost current data: %s %v", name, err)
	}
	if err = s.c.Auditor.Log(ctx, audit.Entry{Action: "test.rollback", Entity: "test", EntityID: strconv.Itoa(1)}); err != nil {
		t.Fatal(err)
	}
}
