package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"ta-payment-back/internal/audit"
)

const CourseCodeMaxLength = 24
const courseCodeInvalid = "รหัสวิชาไม่ตรงกับเงื่อนไขที่เจ้าหน้าที่กำหนด กรุณาตรวจรูปแบบรหัสวิชา"

type CourseCodeRule struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Prefix  string `json:"prefix"`
	Letters int    `json:"letters"`
	Digits  int    `json:"digits"`
}
type CourseCodePolicy struct {
	Version       int64            `json:"version"`
	Rules         []CourseCodeRule `json:"rules"`
	UpdatedAt     time.Time        `json:"updated_at"`
	UpdatedByName string           `json:"updated_by_name"`
}
type CourseCodePolicyUpdate struct {
	Version int64            `json:"version"`
	Rules   []CourseCodeRule `json:"rules"`
	Reason  string           `json:"reason"`
}
type CourseCodePolicyHistory struct {
	Version   int64            `json:"version"`
	Rules     []CourseCodeRule `json:"rules"`
	Reason    string           `json:"reason"`
	ActorName string           `json:"actor_name"`
	At        time.Time        `json:"at"`
}

func defaultCourseCodeRules() []CourseCodeRule {
	return []CourseCodeRule{{Kind: "digits", Digits: 6}, {Kind: "letters", Letters: 2, Digits: 6}}
}
func asciiChars(s string, lo, hi byte) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < lo || s[i] > hi {
			return false
		}
	}
	return true
}
func courseCodeMatches(code string, rules []CourseCodeRule) bool {
	if len(code) == 0 || len(code) > CourseCodeMaxLength {
		return false
	}
	for _, r := range rules {
		if r.Digits < 1 || r.Digits > 12 || len(code) < r.Digits {
			continue
		}
		head, tail := code[:len(code)-r.Digits], code[len(code)-r.Digits:]
		if !asciiChars(tail, '0', '9') {
			continue
		}
		if r.Kind == "digits" && head == "" || r.Kind == "prefix" && head == r.Prefix || r.Kind == "letters" && len(head) == r.Letters && asciiChars(head, 'A', 'Z') {
			return true
		}
	}
	return false
}
func selectedCourseCodeRules(options [][]CourseCodeRule) []CourseCodeRule {
	if len(options) > 0 {
		return options[0]
	}
	return defaultCourseCodeRules()
}
func readCourseCodePolicy(ctx context.Context, q querier, lock bool) (CourseCodePolicy, error) {
	var p CourseCodePolicy
	var raw []byte
	query := `SELECT version,rules,updated_at,updated_by_name FROM course_code_policy WHERE id`
	if lock {
		query += " FOR UPDATE"
	}
	if err := q.QueryRow(ctx, query).Scan(&p.Version, &raw, &p.UpdatedAt, &p.UpdatedByName); err != nil {
		return p, err
	}
	err := json.Unmarshal(raw, &p.Rules)
	return p, err
}
func (s *TeachingService) CourseCodePolicy(ctx context.Context) (CourseCodePolicy, error) {
	return readCourseCodePolicy(ctx, s.pool, false)
}
func (s *TeachingService) validateCourseCode(ctx context.Context, code string) error {
	p, err := s.CourseCodePolicy(ctx)
	if err != nil {
		return err
	}
	if !courseCodeMatches(code, p.Rules) {
		return Invalid(courseCodeInvalid)
	}
	return nil
}
func normalizeCourseCodeRules(rules []CourseCodeRule) error {
	if len(rules) < 1 || len(rules) > 50 {
		return Invalid("ต้องคงเงื่อนไขรหัสวิชาอย่างน้อย 1 เงื่อนไข และไม่เกิน 50 เงื่อนไข")
	}
	ids := map[uuid.UUID]bool{}
	forms := map[string]bool{}
	for i := range rules {
		r := &rules[i]
		r.Name = strings.TrimSpace(r.Name)
		r.Prefix = strings.ToUpper(strings.TrimSpace(r.Prefix))
		id, e := uuid.Parse(r.ID)
		if e != nil || id == uuid.Nil || ids[id] {
			return Invalid("รหัสเงื่อนไขไม่ถูกต้องหรือซ้ำกัน")
		}
		r.ID = id.String()
		ids[id] = true
		if utf8.RuneCountInString(r.Name) < 1 || utf8.RuneCountInString(r.Name) > 100 || strings.ContainsAny(r.Name, "\r\n") || r.Digits < 1 || r.Digits > 12 {
			return Invalid("ระบุชื่อเงื่อนไข 1–100 ตัวอักษร และจำนวนตัวเลข 1–12 หลัก")
		}
		switch r.Kind {
		case "digits":
			if r.Prefix != "" || r.Letters != 0 {
				return Invalid("รูปแบบตัวเลขล้วนต้องไม่มีอักษรนำหน้า")
			}
		case "prefix":
			if !asciiChars(r.Prefix, 'A', 'Z') || len(r.Prefix) > 8 || r.Letters != 0 {
				return Invalid("คำนำหน้าต้องเป็นตัวอักษรอังกฤษ A–Z จำนวน 1–8 ตัว")
			}
		case "letters":
			if r.Prefix != "" || r.Letters < 1 || r.Letters > 8 {
				return Invalid("จำนวนตัวอักษรนำหน้าต้องอยู่ระหว่าง 1–8 ตัว")
			}
		default:
			return Invalid("ชนิดเงื่อนไขรหัสวิชาไม่ถูกต้อง")
		}
		key := fmt.Sprintf("%s/%s/%d/%d", r.Kind, r.Prefix, r.Letters, r.Digits)
		if forms[key] {
			return Invalid("มีเงื่อนไขรูปแบบเดียวกันซ้ำแล้ว")
		}
		forms[key] = true
	}
	return nil
}
func (s *TeachingService) UpdateCourseCodePolicy(ctx context.Context, actor uuid.UUID, in CourseCodePolicyUpdate) (CourseCodePolicy, error) {
	var zero CourseCodePolicy
	priv, err := isPrivileged(ctx, s.pool, actor)
	if err != nil {
		return zero, err
	}
	if !priv {
		return zero, ErrForbidden
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if utf8.RuneCountInString(in.Reason) < 3 || utf8.RuneCountInString(in.Reason) > 500 {
		return zero, Invalid("กรุณาระบุเหตุผล 3–500 ตัวอักษร")
	}
	if err = normalizeCourseCodeRules(in.Rules); err != nil {
		return zero, err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return zero, err
	}
	defer tx.Rollback(ctx)
	before, err := readCourseCodePolicy(ctx, tx, true)
	if err != nil {
		return zero, err
	}
	if before.Version != in.Version {
		return zero, Conflict("เงื่อนไขถูกเปลี่ยนจากที่อื่น กรุณาโหลดข้อมูลใหม่ก่อนบันทึก")
	}
	// Validate every primary/alternate/section identity, including old terms.
	// The row lock and write triggers serialize concurrent imports and edits.
	rows, err := tx.Query(ctx, `SELECT code FROM teaching_courses UNION SELECT unnest(alt_codes) FROM teaching_courses UNION SELECT course_code FROM sections WHERE course_code IS NOT NULL`)
	if err != nil {
		return zero, err
	}
	bad := []string{}
	for rows.Next() {
		var code string
		if err = rows.Scan(&code); err != nil {
			rows.Close()
			return zero, err
		}
		if !courseCodeMatches(code, in.Rules) && len(bad) < 5 {
			bad = append(bad, code)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return zero, err
	}
	if len(bad) > 0 {
		return zero, Conflict(fmt.Sprintf("บันทึกไม่ได้ เพราะรหัสวิชาเดิมจะไม่ผ่านเงื่อนไข: %s กรุณาเพิ่มเงื่อนไขรองรับก่อน", strings.Join(bad, ", ")))
	}
	var name string
	if err = tx.QueryRow(ctx, `SELECT trim(first_name||' '||last_name) FROM users WHERE id=$1 AND is_active AND deleted_at IS NULL`, actor).Scan(&name); err != nil {
		return zero, err
	}
	raw, err := json.Marshal(in.Rules)
	if err != nil {
		return zero, err
	}
	if _, err = tx.Exec(ctx, `UPDATE course_code_policy SET version=version+1,rules=$1,updated_by_name=$2,updated_at=clock_timestamp() WHERE id`, raw, name); err != nil {
		return zero, err
	}
	after, err := readCourseCodePolicy(ctx, tx, false)
	if err != nil {
		return zero, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO course_code_policy_history(version,rules,reason,actor_name,at) VALUES($1,$2,$3,$4,$5)`, after.Version, raw, in.Reason, name, after.UpdatedAt); err != nil {
		return zero, err
	}
	if err = s.aud.LogTx(ctx, tx, audit.Entry{ActorID: &actor, Action: "course_code_policy.update", Entity: "course_code_policy", EntityID: "policy", Before: before, After: after, Note: in.Reason}); err != nil {
		return zero, err
	}
	return after, tx.Commit(ctx)
}
func (s *TeachingService) CourseCodePolicyHistory(ctx context.Context, offset int) ([]CourseCodePolicyHistory, error) {
	rows, err := s.pool.Query(ctx, `SELECT version,rules,reason,actor_name,at FROM course_code_policy_history ORDER BY version DESC LIMIT 21 OFFSET $1`, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CourseCodePolicyHistory{}
	for rows.Next() {
		var h CourseCodePolicyHistory
		var raw []byte
		if err = rows.Scan(&h.Version, &raw, &h.Reason, &h.ActorName, &h.At); err != nil {
			return nil, err
		}
		if err = json.Unmarshal(raw, &h.Rules); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
