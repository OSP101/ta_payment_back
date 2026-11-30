package support

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"ta-payment-back/internal/audit"
)

type AdviceStep struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Path  string `json:"path"`
}
type ArticleContent struct {
	Title        string       `json:"title"`
	Summary      string       `json:"summary"`
	Category     string       `json:"category"`
	Audience     string       `json:"audience"`
	Steps        []AdviceStep `json:"steps"`
	GuidePath    string       `json:"guide_path"`
	Owner        string       `json:"owner"`
	ReviewOn     string       `json:"review_on"`
	Causes       string       `json:"causes"`
	Verification string       `json:"verification"`
	Escalation   string       `json:"escalation"`
}
type Article struct {
	ID                uuid.UUID      `json:"id"`
	Content           ArticleContent `json:"content"`
	Revision          int            `json:"revision"`
	PublishedRevision *int           `json:"published_revision,omitempty"`
	PublishedAt       *time.Time     `json:"published_at,omitempty"`
	ArchivedAt        *time.Time     `json:"archived_at,omitempty"`
	HasDraft          bool           `json:"has_draft"`
}
type Advice struct {
	ArticleID uuid.UUID `json:"article_id"`
	Version   int       `json:"version"`
	ArticleContent
}
type ArticleQuery struct {
	Search, Audience, Cursor string
	Manage                   bool
}
type ArticlePage struct {
	Articles []Article `json:"articles"`
	Next     string    `json:"next"`
}
type articleCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

func validAdvicePath(p string, guide bool) bool {
	if p == "" {
		return true
	}
	if len(p) > 300 || strings.ContainsAny(p, "%?:") {
		return false
	}
	for _, r := range p {
		if unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	if guide {
		path, anchor, found := strings.Cut(p, "#")
		if found && (anchor == "" || strings.ContainsAny(anchor, "/#\\")) {
			return false
		}
		return strings.HasPrefix(path, "/docs/") && validPath(path)
	}
	return validPath(p)
}
func normalizeArticle(c ArticleContent, publish bool) (ArticleContent, error) {
	clean := func(p *string, max int) bool {
		*p = strings.TrimSpace(*p)
		return utf8.ValidString(*p) && utf8.RuneCountInString(*p) <= max
	}
	if !clean(&c.Title, 160) || c.Title == "" || !clean(&c.Summary, 700) || !clean(&c.Category, 60) || !clean(&c.Owner, 120) || !clean(&c.Causes, 1200) || !clean(&c.Verification, 1200) || !clean(&c.Escalation, 1200) || len(c.Steps) > 12 {
		return c, ErrInvalid
	}
	if c.Audience != "public" && c.Audience != "desk" {
		return c, ErrInvalid
	}
	if !validAdvicePath(c.GuidePath, true) {
		return c, ErrInvalid
	}
	if c.ReviewOn != "" {
		if _, e := time.Parse("2006-01-02", c.ReviewOn); e != nil {
			return c, ErrInvalid
		}
	}
	if c.Steps == nil {
		c.Steps = []AdviceStep{}
	}
	for i := range c.Steps {
		step := &c.Steps[i]
		if !clean(&step.Title, 160) || !clean(&step.Body, 1200) || !validAdvicePath(step.Path, false) {
			return c, ErrInvalid
		}
		if publish && (step.Title == "" || step.Body == "") {
			return c, ErrInvalid
		}
	}
	if publish && (c.Summary == "" || len(c.Steps) == 0 || c.Owner == "" || c.ReviewOn == "") {
		return c, ErrInvalid
	}
	return c, nil
}
func (s *Service) Articles(ctx context.Context, user uuid.UUID, q ArticleQuery) (ArticlePage, error) {
	out := ArticlePage{Articles: []Article{}}
	meta, e := s.Meta(ctx, user)
	if e != nil {
		return out, e
	}
	if q.Manage && !meta.Desk || q.Audience == "desk" && !meta.Desk {
		return out, ErrForbidden
	}
	q.Search = strings.TrimSpace(q.Search)
	if utf8.RuneCountInString(q.Search) > 120 || q.Audience != "" && q.Audience != "public" && q.Audience != "desk" {
		return out, ErrInvalid
	}
	var cursor articleCursor
	hasCursor := q.Cursor != ""
	if hasCursor {
		if len(q.Cursor) > 256 {
			return out, ErrInvalid
		}
		raw, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.ID == uuid.Nil || cursor.At.IsZero() {
			return out, ErrInvalid
		}
	}
	content := "published"
	date := "published_at"
	if q.Manage {
		content = "draft"
		date = "updated_at"
	}
	rows, e := s.Pool.Query(ctx, `SELECT id,`+content+`,revision,published_revision,published_at,archived_at,draft IS DISTINCT FROM published,`+date+`
 FROM support_articles WHERE ($1 OR (published IS NOT NULL AND archived_at IS NULL AND (published->>'audience'='public' OR $2)))
 AND ($3='' OR `+content+`->>'audience'=$3) AND ($4='' OR strpos(lower((`+content+`)::text),lower($4))>0)
 AND (NOT $5 OR (`+date+`,id)<($6,$7)) ORDER BY `+date+` DESC,id DESC LIMIT 31`, q.Manage, meta.Desk, q.Audience, q.Search, hasCursor, cursor.At, cursor.ID)
	if e != nil {
		return out, e
	}
	defer rows.Close()
	dates := []time.Time{}
	for rows.Next() {
		var a Article
		var at time.Time
		if e = rows.Scan(&a.ID, &a.Content, &a.Revision, &a.PublishedRevision, &a.PublishedAt, &a.ArchivedAt, &a.HasDraft, &at); e != nil {
			return out, e
		}
		if !q.Manage {
			a.Revision = *a.PublishedRevision
			a.HasDraft = false
		}
		out.Articles = append(out.Articles, a)
		dates = append(dates, at)
	}
	if e = rows.Err(); e != nil {
		return out, e
	}
	if len(out.Articles) > 30 {
		out.Articles = out.Articles[:30]
		raw, _ := json.Marshal(articleCursor{dates[29], out.Articles[29].ID})
		out.Next = base64.RawURLEncoding.EncodeToString(raw)
	}
	return out, nil
}
func (s *Service) Article(ctx context.Context, user, id uuid.UUID, manage bool) (Article, error) {
	var a Article
	meta, e := s.Meta(ctx, user)
	if e != nil {
		return a, e
	}
	if manage && !meta.Desk {
		return a, ErrForbidden
	}
	field := "published"
	if manage {
		field = "draft"
	}
	e = s.Pool.QueryRow(ctx, `SELECT id,`+field+`,revision,published_revision,published_at,archived_at,draft IS DISTINCT FROM published FROM support_articles
 WHERE id=$1 AND ($2 OR (published IS NOT NULL AND archived_at IS NULL AND (published->>'audience'='public' OR $3)))`, id, manage, meta.Desk).Scan(&a.ID, &a.Content, &a.Revision, &a.PublishedRevision, &a.PublishedAt, &a.ArchivedAt, &a.HasDraft)
	if errors.Is(e, pgx.ErrNoRows) {
		return a, ErrForbidden
	}
	if e == nil && !manage {
		a.Revision = *a.PublishedRevision
		a.HasDraft = false
	}
	return a, e
}
func (s *Service) SaveArticle(ctx context.Context, user, id uuid.UUID, revision int, content ArticleContent) (Article, error) {
	meta, e := s.Meta(ctx, user)
	if e != nil {
		return Article{}, e
	}
	if !meta.Desk {
		return Article{}, ErrForbidden
	}
	content, e = normalizeArticle(content, false)
	if e != nil {
		return Article{}, e
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return Article{}, e
	}
	defer tx.Rollback(ctx)
	if e = takeRate(ctx, tx, user, "knowledge", 30); e != nil {
		return Article{}, e
	}
	if id == uuid.Nil {
		if revision != 0 {
			return Article{}, ErrInvalid
		}
		id = uuid.New()
		_, e = tx.Exec(ctx, `INSERT INTO support_articles(id,draft,created_by,updated_by) VALUES($1,$2,$3,$3)`, id, content, user)
	} else {
		var tag interface{ RowsAffected() int64 }
		tag, e = tx.Exec(ctx, `UPDATE support_articles SET draft=$3,revision=revision+1,updated_by=$4,updated_at=now() WHERE id=$1 AND revision=$2 AND archived_at IS NULL`, id, revision, content, user)
		if e == nil && tag.RowsAffected() != 1 {
			return Article{}, ErrConflict
		}
	}
	if e != nil {
		return Article{}, e
	}
	if e = audit.New(s.Pool).LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "support.article.draft", Entity: "support_article", EntityID: id.String()}); e != nil {
		return Article{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Article{}, e
	}
	return s.Article(ctx, user, id, true)
}
func (s *Service) ArticleState(ctx context.Context, user, id uuid.UUID, revision int, action string) (Article, error) {
	meta, e := s.Meta(ctx, user)
	if e != nil {
		return Article{}, e
	}
	if !meta.Admin {
		return Article{}, ErrForbidden
	}
	tx, e := s.Pool.Begin(ctx)
	if e != nil {
		return Article{}, e
	}
	defer tx.Rollback(ctx)
	var content ArticleContent
	var current int
	var archived *time.Time
	e = tx.QueryRow(ctx, `SELECT draft,revision,archived_at FROM support_articles WHERE id=$1 FOR UPDATE`, id).Scan(&content, &current, &archived)
	if errors.Is(e, pgx.ErrNoRows) {
		return Article{}, ErrForbidden
	}
	if e != nil {
		return Article{}, e
	}
	if current != revision {
		return Article{}, ErrConflict
	}
	switch action {
	case "publish":
		if archived != nil {
			return Article{}, ErrConflict
		}
		if _, e = normalizeArticle(content, true); e != nil {
			return Article{}, e
		}
		_, e = tx.Exec(ctx, `UPDATE support_articles SET published=draft,published_revision=revision+1,published_at=now(),revision=revision+1,updated_by=$2,updated_at=now() WHERE id=$1`, id, user)
	case "archive":
		_, e = tx.Exec(ctx, `UPDATE support_articles SET archived_at=now(),revision=revision+1,updated_by=$2,updated_at=now() WHERE id=$1`, id, user)
	case "restore":
		_, e = tx.Exec(ctx, `UPDATE support_articles SET archived_at=NULL,revision=revision+1,updated_by=$2,updated_at=now() WHERE id=$1`, id, user)
	default:
		return Article{}, ErrInvalid
	}
	if e != nil {
		return Article{}, e
	}
	if e = audit.New(s.Pool).LogTx(ctx, tx, audit.Entry{ActorID: &user, Action: "support.article." + action, Entity: "support_article", EntityID: id.String()}); e != nil {
		return Article{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return Article{}, e
	}
	return s.Article(ctx, user, id, true)
}

// The server resolves the approved version, never accepts a client-authored card.
func adviceForSend(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int, internal, desk bool) (*Advice, error) {
	if !desk {
		return nil, ErrForbidden
	}
	var a Advice
	a.ArticleID = id
	e := tx.QueryRow(ctx, `SELECT published,published_revision FROM support_articles WHERE id=$1 AND published IS NOT NULL AND archived_at IS NULL`, id).Scan(&a.ArticleContent, &a.Version)
	if errors.Is(e, pgx.ErrNoRows) {
		return nil, ErrForbidden
	}
	if e != nil {
		return nil, e
	}
	if a.Version != version {
		return nil, ErrConflict
	}
	if a.Audience != "public" && !internal {
		return nil, ErrForbidden
	}
	return &a, nil
}
