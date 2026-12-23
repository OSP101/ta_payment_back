package service

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"log"

	"ta-payment-back/internal/antivirus"
	"ta-payment-back/internal/audit"
	"ta-payment-back/internal/config"
	"ta-payment-back/internal/mail"
	"ta-payment-back/internal/pii"
	"ta-payment-back/internal/ssonext"
	"ta-payment-back/internal/storage"
	"ta-payment-back/internal/support"
)

// Container groups all domain services and shared deps.
type Container struct {
	Pool    *pgxpool.Pool
	Storage storage.Store
	Mailer  *mail.Mailer
	Auditor *audit.Auditor
	Cfg     config.Config
	// AV is the ONE antivirus scanner instance for the whole process — see
	// ScanUpload (upload_scan.go). Exported so it is shared, not one scanner
	// per service each independently deciding whether to bother calling it.
	AV antivirus.Scanner

	Sessions          *SessionService
	Appointment       *AppointmentOrderService
	Users             *UserService
	Courses           *CourseService
	Teaching          *TeachingService
	TARequest         *TARequestService
	Docs              *DocsService
	Budget            *BudgetService
	Workload          *WorkloadService
	WorkLog           *WorkLogService
	Export            *ExportService
	Announce          *AnnounceService
	Notify            *NotifyService
	Dashboard         *DashboardService
	AdminOfficers     *AdminOfficerService
	SubmissionPeriods *SubmissionPeriodService
	ExportBatches     *ExportBatchService
	Holiday           *HolidayService
	DocProgress       *DocumentProgressService
	PublicNotices     *PublicNoticeService
	MFA               *MFAService
	SSO               *SSOService
	DataDeletion      *DataDeletionService
	Enrollments       *EnrollmentService
	TDBM              *TDBMService
	RegEnrolment      *RegEnrolmentService
	Audit             *AuditService
	MailSettings      *MailSettingsService
	DatabaseBackup    *DatabaseBackupService
	Support           *support.Service
}

func NewContainer(pool *pgxpool.Pool, store storage.Store, mailer *mail.Mailer, auditor *audit.Auditor, cfg config.Config, piiCipher *pii.Cipher, totpCipher *pii.Cipher) *Container {
	observeMailDelivery(mailer, auditor)
	c := &Container{Pool: pool, Storage: store, Mailer: mailer, Auditor: auditor, Cfg: cfg}
	c.Support = support.New(pool)
	c.Sessions = &SessionService{pool: pool}
	c.Audit = &AuditService{pool: pool, store: store}
	c.Users = &UserService{pool: pool, aud: auditor}
	c.Courses = &CourseService{pool: pool, aud: auditor}
	// APP_BASE_URL may list several addresses (dev: localhost and the LAN
	// IP); e-mail links take the first, as the SSO redirect does. The whole
	// list used to be prepended, giving "http://a,http://b/ta" links.
	c.Notify = &NotifyService{pool: pool, mailer: mailer, baseURL: config.PrimaryBaseURL(cfg.AppBaseURL)}
	if cfg.AsyncNotifications {
		c.Notify.queueCipher = piiCipher
	}
	c.Users.notify = c.Notify
	c.Teaching = &TeachingService{pool: pool, aud: auditor, notify: c.Notify, fontDir: cfg.FontDir}
	c.Budget = &BudgetService{pool: pool}
	c.TARequest = &TARequestService{pool: pool, aud: auditor, budget: c.Budget, notify: c.Notify}
	// A nil scanner is not allowed: antivirus.New returns the Disabled no-op when
	// CLAMAV_ADDR is unset, so the upload path always has something to ask.
	av := antivirus.New(cfg.ClamAVAddr, cfg.ClamAVTimeout)
	if !av.Enabled() {
		log.Printf("WARNING: CLAMAV_ADDR is not set — uploaded documents are NOT virus-scanned")
	}
	c.AV = av
	c.Docs = &DocsService{requests: c.TARequest, pool: pool, aud: auditor, store: store, av: av, pii: piiCipher, notify: c.Notify}
	// Workload holds a back-reference to TARequest so saving a TA timetable can
	// finalise the requests that were waiting for it (deferred-decision model).
	c.Workload = &WorkloadService{pool: pool, aud: auditor, requests: c.TARequest}
	c.WorkLog = &WorkLogService{pool: pool, aud: auditor, budget: c.Budget, notify: c.Notify}
	c.Export = &ExportService{pool: pool, aud: auditor, notify: c.Notify, store: store, budget: c.Budget, teaching: c.Teaching, users: c.Users, docs: c.Docs}
	// Back-reference, set after both exist: approving is what moves the budget,
	// and the settlement that decides the shortfall lives on Export.
	c.WorkLog.export = c.Export
	c.Announce = &AnnounceService{pool: pool, aud: auditor, notify: c.Notify}
	c.Dashboard = &DashboardService{pool: pool}
	c.AdminOfficers = &AdminOfficerService{pool: pool, aud: auditor}
	c.SubmissionPeriods = &SubmissionPeriodService{pool: pool, aud: auditor, notify: c.Notify}
	c.ExportBatches = &ExportBatchService{pool: pool, aud: auditor}
	c.DocProgress = &DocumentProgressService{pool: pool, aud: auditor, notify: c.Notify, export: c.Export}
	c.PublicNotices = &PublicNoticeService{pool: pool, docs: c.DocProgress}
	c.Appointment = &AppointmentOrderService{pool: pool, aud: auditor, fontDir: cfg.FontDir, notify: c.Notify}
	c.Dashboard.appointments = c.Appointment
	c.Holiday = &HolidayService{pool: pool, aud: auditor, notify: c.Notify}
	c.MFA = &MFAService{pool: pool, aud: auditor, totp: totpCipher}
	c.Users.mfa = c.MFA
	c.Docs.mfa = c.MFA
	c.WorkLog.mfa = c.MFA
	c.SSO = &SSOService{users: c.Users, aud: auditor, store: store}
	if cfg.SSOEnabled {
		c.SSO.client = &ssonext.Client{
			LoginBase: cfg.SSOLoginBase, APIBase: cfg.SSOAPIBase,
			AppID: cfg.SSOAppID, ClientID: cfg.SSOClientID, ClientSecret: cfg.SSOSecret,
			RedirectURL: cfg.SSORedirect,
		}
	}
	c.DataDeletion = &DataDeletionService{
		pool: pool, aud: auditor, docs: c.Docs, users: c.Users, support: c.Support,
		sessions: c.Sessions, notify: c.Notify, store: store,
	}
	c.Enrollments = &EnrollmentService{pool: pool, aud: auditor}
	c.TDBM = &TDBMService{pool: pool, aud: auditor, source: &tdbmMariaDBSource{cfg: cfg}}
	c.RegEnrolment = NewRegEnrolmentService(pool, cfg.RegKKUBaseURL, cfg.RegKKULegacyBaseURL)
	// Back-reference, set after both exist (same pattern as WorkLog.export
	// above): lets a course/section write trigger an immediate re-match
	// instead of waiting for the next TDBM sync — see TeachingService.tdbm's
	// doc comment.
	c.Teaching.tdbm = c.TDBM
	c.Teaching.requests = c.TARequest
	c.MailSettings = &MailSettingsService{pool: pool, aud: auditor, mailer: mailer}
	c.DatabaseBackup = &DatabaseBackupService{c: c, mailer: mail.New(cfg)}
	return c
}
