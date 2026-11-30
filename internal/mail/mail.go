package mail

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log"
	"mime"
	"mime/multipart"
	netmail "net/mail"
	"net/textproto"
	"strings"
	"ta-payment-back/internal/telemetry"
	"time"

	"github.com/google/uuid"
	"ta-payment-back/internal/config"
)

// logoPNG is the college symbol in white, for the brand-coloured e-mail
// header (160 px square, shown at 56 for sharp high-DPI rendering). It
// travels inside the message as an inline part rather than as a link to the
// web server: mail clients block remote images by default, and
// the site may only be reachable on the campus network.
//
//go:embed logo.png
var logoPNG []byte

// LogoCID is what an HTML body puts in <img src="cid:..."> to show the logo.
// The part is attached only when the body actually references it.
const LogoCID = "college-logo@ta-payment"

// LogoPNG returns the embedded logo, for previews that cannot use cid:.
func LogoPNG() []byte { return logoPNG }

type Mailer struct {
	cfg config.Config
	// rootCAs overrides the system roots; nil in production. Tests set it to
	// trust their own fake relay's certificate.
	rootCAs *x509.CertPool
	observe func(context.Context, DeliveryEvent)
}

func New(cfg config.Config) *Mailer { return &Mailer{cfg: cfg} }

// Message is one e-mail. Text is the plain-text alternative; mail clients that
// do not render HTML show it, and spam filters score HTML-only mail worse.
type Message struct {
	To      string
	Subject string
	HTML    string
	Text    string
	// Attachments travel as downloadable files after the letter. Kept small:
	// the KKU relay and the receiving mailboxes cap message size.
	Attachments []Attachment
}

// Attachment is one file sent with a message.
type Attachment struct {
	Name        string // shown to the recipient; may be Thai
	ContentType string
	Data        []byte
}

// stripCRLF removes header-breaking characters from a value that is about to
// be placed on a header line. SMTP headers are delimited by CRLF, so a value
// carrying its own CRLF would END the header and start writing new ones —
// classic header injection, e.g. a Subject that smuggles in a Bcc. Values
// here come from announcement titles and typed addresses, which are
// staff-authored today, but "trusted today" is not a property of the wire
// format.
func stripCRLF(s string) string {
	s = strings.ReplaceAll(s, "\r", "")
	return strings.ReplaceAll(s, "\n", " ")
}

// Send delivers an HTML-only message. Kept for callers that have no text form.
// Enabled reports whether a real SMTP transport is configured.
func (m *Mailer) Enabled() bool { return m != nil && strings.TrimSpace(m.cfg.SMTPHost) != "" }

func (m *Mailer) Send(to, subject, html string) error {
	return m.SendMessage(Message{To: to, Subject: subject, HTML: html})
}

func (m *Mailer) SendMessage(msg Message) error {
	return m.SendMessageContext(context.Background(), msg)
}

func (m *Mailer) SendMessageContext(ctx context.Context, msg Message) (result error) {
	ctx, finish := telemetry.StartOperation(ctx, "mail.send")
	event := DeliveryEvent{DeliveryMeta: DeliveryMetaFrom(ctx), ID: uuid.NewString(), To: stripCRLF(strings.TrimSpace(msg.To)), Subject: stripCRLF(msg.Subject), From: m.envelopeFrom(), StartedAt: time.Now(), Status: "started"}
	if m.observe != nil {
		m.observe(ctx, event)
	}
	defer func() {
		now := time.Now()
		event.FinishedAt = &now
		event.Millis = now.Sub(event.StartedAt).Milliseconds()
		event.Status = "accepted"
		if m.cfg.SMTPHost == "" {
			event.Status = "skipped"
		} else if result != nil {
			event.Status = "failed"
			event.Error = Explain(result)
			if m.cfg.SMTPPass != "" {
				event.Error = strings.ReplaceAll(event.Error, m.cfg.SMTPPass, "[redacted]")
			}
		}
		if m.observe != nil {
			m.observe(ctx, event)
		}
	}()
	defer func() { finish(result) }()
	if m.cfg.SMTPHost == "" {
		telemetry.Operations.WithLabelValues("mail.skipped", "disabled").Inc()
		log.Printf("[mail-disabled] delivery skipped")
		return nil
	}
	to := stripCRLF(strings.TrimSpace(msg.To))
	raw, err := buildMessage(m.fromHeader(), msg, time.Now())
	if err != nil {
		return err
	}
	return m.deliverContext(ctx, to, raw)
}

// envelopeFrom is the bare sender address for MAIL FROM. MailFrom may be
// written "Name <addr>"; the envelope takes only the address.
func (m *Mailer) envelopeFrom() string {
	if a, err := netmail.ParseAddress(m.cfg.MailFrom); err == nil {
		return a.Address
	}
	return strings.TrimSpace(m.cfg.MailFrom)
}

// fromHeader is the From: line, "COCO TAS <no-reply-coco-tas@kku.ac.th>",
// with a non-ASCII name RFC 2047-encoded so receivers do not drop or garble it.
//
// Name precedence: MAILER_FROM_NAME, then a name written in the address itself
// ("ชื่อระบบ <noreply@kku.ac.th>", as EMAIL_FROM is), then the system's name.
func (m *Mailer) fromHeader() string {
	name := strings.TrimSpace(m.cfg.MailFromName)
	if a, err := netmail.ParseAddress(m.cfg.MailFrom); err == nil && name == "" {
		name = a.Name
	}
	if name == "" {
		name = defaultFromName
	}
	return (&netmail.Address{Name: name, Address: m.envelopeFrom()}).String()
}

// defaultFromName is the sender name when the settings give none.
const defaultFromName = "COCO TAS"

// buildMessage renders the full RFC 5322 message:
//
//	multipart/mixed             (only when there are attachments)
//	├── multipart/alternative
//	│   ├── text/plain          (only when Text is set)
//	│   └── multipart/related
//	│       ├── text/html
//	│       └── image/png       (the logo, only when the HTML references it)
//	└── attachment …
//
// Date and Message-ID are required or strongly expected by receivers; their
// absence was one of the reasons these mails could land in spam.
func buildMessage(from string, msg Message, now time.Time) ([]byte, error) {
	from = stripCRLF(from)
	to := stripCRLF(strings.TrimSpace(msg.To))
	// Q-encode the subject: it doubles as the CRLF guard (encoded form has no
	// raw newlines) and fixes Thai subjects, which are naked UTF-8 on a header
	// line without it — some receivers render that as mojibake.
	subjectText := strings.TrimSpace(stripCRLF(msg.Subject))
	const subjectPrefix = "[COCO TAS]"
	if subjectText != subjectPrefix && !strings.HasPrefix(subjectText, subjectPrefix+" ") {
		subjectText = strings.TrimSpace(subjectPrefix + " " + subjectText)
	}
	subject := mime.QEncoding.Encode("utf-8", subjectText)

	var buf bytes.Buffer
	fmt.Fprintf(&buf, "From: %s\r\nTo: %s\r\nSubject: %s\r\n", from, to, subject)
	fmt.Fprintf(&buf, "Date: %s\r\nMessage-ID: %s\r\nMIME-Version: 1.0\r\n",
		now.Format(time.RFC1123Z), messageID(from))

	// With attachments the letter becomes the first part of a multipart/mixed;
	// without, it is the whole body as before.
	var mixed *multipart.Writer
	body := &buf
	var altBuf bytes.Buffer
	if len(msg.Attachments) > 0 {
		mixed = multipart.NewWriter(&buf)
		fmt.Fprintf(&buf, "Content-Type: multipart/mixed; boundary=%q\r\n\r\n", mixed.Boundary())
		body = &altBuf
	}

	alt := multipart.NewWriter(body)
	if mixed == nil {
		fmt.Fprintf(&buf, "Content-Type: multipart/alternative; boundary=%q\r\n\r\n", alt.Boundary())
	}

	if msg.Text != "" {
		if err := writeBase64Part(alt, textproto.MIMEHeader{
			"Content-Type": {"text/plain; charset=UTF-8"},
		}, []byte(msg.Text)); err != nil {
			return nil, err
		}
	}

	var rel bytes.Buffer
	related := multipart.NewWriter(&rel)
	if err := writeBase64Part(related, textproto.MIMEHeader{
		"Content-Type": {"text/html; charset=UTF-8"},
	}, []byte(msg.HTML)); err != nil {
		return nil, err
	}
	if strings.Contains(msg.HTML, "cid:"+LogoCID) {
		if err := writeBase64Part(related, textproto.MIMEHeader{
			"Content-Type":        {`image/png; name="logo.png"`},
			"Content-ID":          {"<" + LogoCID + ">"},
			"Content-Disposition": {`inline; filename="logo.png"`},
		}, logoPNG); err != nil {
			return nil, err
		}
	}
	if err := related.Close(); err != nil {
		return nil, err
	}
	relPart, err := alt.CreatePart(textproto.MIMEHeader{
		"Content-Type": {fmt.Sprintf("multipart/related; boundary=%q", related.Boundary())},
	})
	if err != nil {
		return nil, err
	}
	if _, err := relPart.Write(rel.Bytes()); err != nil {
		return nil, err
	}
	if err := alt.Close(); err != nil {
		return nil, err
	}
	if mixed == nil {
		return buf.Bytes(), nil
	}

	altPart, err := mixed.CreatePart(textproto.MIMEHeader{
		"Content-Type": {fmt.Sprintf("multipart/alternative; boundary=%q", alt.Boundary())},
	})
	if err != nil {
		return nil, err
	}
	if _, err := altPart.Write(altBuf.Bytes()); err != nil {
		return nil, err
	}
	for _, a := range msg.Attachments {
		ct := a.ContentType
		if ct == "" {
			ct = "application/octet-stream"
		}
		// FormatMediaType writes a Thai file name in RFC 2231 form, which is
		// also the CRLF guard: the encoded value cannot break the header line.
		name := stripCRLF(a.Name)
		if err := writeBase64Part(mixed, textproto.MIMEHeader{
			"Content-Type":        {mime.FormatMediaType(ct, map[string]string{"name": name})},
			"Content-Disposition": {mime.FormatMediaType("attachment", map[string]string{"filename": name})},
		}, a.Data); err != nil {
			return nil, err
		}
	}
	if err := mixed.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeBase64Part adds one base64 part, wrapped at 76 columns as RFC 2045
// requires. Base64 rather than 8bit because Thai text is multi-byte UTF-8 and
// not every relay on the way is 8BITMIME-clean.
func writeBase64Part(w *multipart.Writer, h textproto.MIMEHeader, body []byte) error {
	h.Set("Content-Transfer-Encoding", "base64")
	p, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	enc := base64.StdEncoding.EncodeToString(body)
	for len(enc) > 76 {
		if _, err := p.Write([]byte(enc[:76] + "\r\n")); err != nil {
			return err
		}
		enc = enc[76:]
	}
	_, err = p.Write([]byte(enc + "\r\n"))
	return err
}

// messageID builds <random@domain-of-sender>. The domain half comes from the
// From address so the id matches the sending domain, as receivers expect.
func messageID(from string) string {
	domain := "ta-payment.local"
	if at := strings.LastIndex(from, "@"); at >= 0 {
		d := strings.Trim(from[at+1:], "> ")
		if d != "" {
			domain = d
		}
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return "<" + hex.EncodeToString(b) + "@" + domain + ">"
}
