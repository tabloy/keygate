package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// Follow-up emails, sent by the hourly sweep (SendFollowUps).
//
// Each automatic email has its own switch, OFF until an admin turns it
// on: unlike the reminders Keygate already sends, these are new mail a
// customer has never had from an install, so upgrading must not start
// it. Their webhook events fire whether or not the email is on, for
// operators who mail from their own tool.
//
// A sweep only acts on trigger moments inside the freshness window (the
// last 48 hours): turning an email on does not mail everybody who was
// ever due, and an email-server outage does not turn into a pile of
// stale mail afterwards. Each send is claimed once (the follow-up's
// dedupe key) in the same transaction that queues it, and checked again
// just before it goes (store.FollowupStillDue).

// Settings.
const (
	// FollowupSettingPrefix + kind = "true" turns an automatic email on.
	FollowupSettingPrefix = "email_followup_"
	// SettingNewsAudience: who gets the upgrade and release news,
	// "consented" (a recorded yes, the default) or "customers" (every
	// current customer who has not said no; needs the notice below).
	SettingNewsAudience = "email_followup_news_audience"
	// SettingNewsPerRun caps the news emails queued per hourly run, so a
	// large release announcement never holds up licence and payment mail.
	SettingNewsPerRun = "email_followup_news_per_run"
	// SettingCustomerEmailNotice is the plain-text notice shown at
	// sign-up and checkout that the customer may get these emails.
	SettingCustomerEmailNotice = "customer_email_notice"
	// MaxCustomerEmailNotice is Stripe Checkout's limit for custom text.
	MaxCustomerEmailNotice = 1200
)

// FollowupFreshness is how far back a trigger moment may lie and still
// be acted on.
const FollowupFreshness = 48 * time.Hour

// ReleaseAnnounceWindow is how long after publishing a release is still
// announced (and fanned out, run by run, under the news cap).
const ReleaseAnnounceWindow = 7 * 24 * time.Hour

// LimitEmailWindow: the activation-limit email goes to a licence at most
// once per this long.
const LimitEmailWindow = 7 * 24 * time.Hour

const defaultNewsPerRun = 500

// followupDefaultDays are the day settings' defaults. went_quiet's is the
// least number of silent days (a plan's check-in interval can raise it).
var followupDefaultDays = map[string][]int{
	model.FollowupNotInstalled:  {3, 10},
	model.FollowupWentQuiet:     {14},
	model.FollowupInvitePending: {5},
	model.NewsUpgrade:           {30},
	model.NewsWinback:           {30},
}

// FollowupDaysKinds are the kinds that take a days setting.
var FollowupDaysKinds = []string{
	model.FollowupNotInstalled, model.FollowupWentQuiet, model.FollowupInvitePending,
	model.NewsUpgrade, model.NewsWinback,
}

// FollowupDaysSetting is the setting that holds kind's days.
func FollowupDaysSetting(kind string) string { return FollowupSettingPrefix + kind + "_days" }

// ParseFollowupDays validates a days setting for kind. Several days are
// allowed only for not-installed; an invite reminder must come before
// the invite expires (7 days).
func ParseFollowupDays(kind, raw string) ([]int, error) {
	days, err := ParseReminderDays(raw)
	if err != nil {
		return nil, err
	}
	if kind != model.FollowupNotInstalled && len(days) > 1 {
		return nil, fmt.Errorf("%s takes one number of days", kind)
	}
	if kind == model.FollowupInvitePending && days[0] > 6 {
		return nil, errors.New("an invite reminder must be sent within 6 days: invites expire after 7")
	}
	return days, nil
}

// FollowupEnabled reports whether an automatic follow-up is switched on.
// Unset or unreadable answers off.
func (c *ExpiryChecker) FollowupEnabled(ctx context.Context, kind string) bool {
	return followupSwitchOn(ctx, c.store, c.logger, kind)
}

func followupSwitchOn(ctx context.Context, s *store.Store, logger *slog.Logger, kind string) bool {
	v, err := s.GetSetting(ctx, FollowupSettingPrefix+kind)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && logger != nil {
			logger.Warn("follow-up switch unreadable; treating it as off", "kind", kind, "error", err)
		}
		return false
	}
	return v == "true"
}

func (c *ExpiryChecker) followupDays(ctx context.Context, kind string) []int {
	raw, err := c.store.GetSetting(ctx, FollowupDaysSetting(kind))
	if err != nil || strings.TrimSpace(raw) == "" {
		return followupDefaultDays[kind]
	}
	days, err := ParseFollowupDays(kind, raw)
	if err != nil {
		c.logger.Warn("invalid follow-up days; using the default", "kind", kind, "value", raw, "error", err)
		return followupDefaultDays[kind]
	}
	return days
}

// NewsAudience is the audience for the upgrade and release news. The
// "customers" audience needs a customer notice: without one, nobody was
// told they might get these emails, so it falls back to "consented".
func NewsAudience(ctx context.Context, s *store.Store) string {
	v, _ := s.GetSetting(ctx, SettingNewsAudience)
	if v != store.AudienceCustomers {
		return store.AudienceConsented
	}
	notice, _ := s.GetSetting(ctx, SettingCustomerEmailNotice)
	if strings.TrimSpace(notice) == "" {
		return store.AudienceConsented
	}
	return store.AudienceCustomers
}

func (c *ExpiryChecker) newsPerRun(ctx context.Context) int {
	v, err := c.store.GetSetting(ctx, SettingNewsPerRun)
	if err != nil {
		return defaultNewsPerRun
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 {
		return defaultNewsPerRun
	}
	return n
}

// followupEvents maps a kind to the webhook event its trigger fires.
var followupEvents = map[string]string{
	model.FollowupNotInstalled:  model.EventLicenseNotActivated,
	model.FollowupWentQuiet:     model.EventActivationWentQuiet,
	model.FollowupInvitePending: model.EventSeatInvitePending,
}

// SendFollowUps runs every automatic follow-up once. now is passed in
// so a test can place a trigger exactly.
func (c *ExpiryChecker) SendFollowUps(ctx context.Context, now time.Time) {
	mailOK := false
	if c.email != nil {
		ok, err := c.email.Configured()
		if err != nil {
			c.logger.Warn("email config unreadable; follow-up emails wait for the next run", "error", err)
		}
		mailOK = ok && err == nil
	}
	run := &followupRun{c: c, now: now, mailOK: mailOK, hooks: map[string]bool{}}
	run.newsLeft = c.newsPerRun(ctx)

	for _, days := range c.followupDays(ctx, model.FollowupNotInstalled) {
		cands, err := c.store.NotInstalledCandidates(ctx, days, now, FollowupFreshness)
		run.handle(ctx, model.FollowupNotInstalled, days, cands, err, func(f *store.FollowupCandidate) string {
			return fmt.Sprintf("%s:%s:%d", model.FollowupNotInstalled, f.LicenseID, days)
		})
	}
	minQuiet := c.followupDays(ctx, model.FollowupWentQuiet)[0]
	cands, err := c.store.WentQuietCandidates(ctx, minQuiet, now, FollowupFreshness)
	run.handle(ctx, model.FollowupWentQuiet, 0, cands, err, func(f *store.FollowupCandidate) string {
		return fmt.Sprintf("%s:%s:%d", model.FollowupWentQuiet, f.LicenseID, f.At.Unix())
	})
	inviteDays := c.followupDays(ctx, model.FollowupInvitePending)[0]
	cands, err = c.store.InvitePendingCandidates(ctx, inviteDays, now, FollowupFreshness)
	run.handle(ctx, model.FollowupInvitePending, inviteDays, cands, err, func(f *store.FollowupCandidate) string {
		return fmt.Sprintf("%s:%s:%d", model.FollowupInvitePending, f.SeatID, f.At.Unix())
	})

	// News: only when switched on (there is no event for them).
	audience := NewsAudience(ctx, c.store)
	if run.mailOK && c.FollowupEnabled(ctx, model.NewsUpgrade) {
		days := c.followupDays(ctx, model.NewsUpgrade)[0]
		cands, err := c.store.UpgradeCandidates(ctx, days, audience, now, FollowupFreshness)
		run.handle(ctx, model.NewsUpgrade, days, cands, err, func(f *store.FollowupCandidate) string {
			return fmt.Sprintf("%s:%s:%s", model.NewsUpgrade, store.NormalizeEmail(f.Email), f.ProductID)
		})
	}
	if run.mailOK && c.FollowupEnabled(ctx, model.NewsWinback) {
		days := c.followupDays(ctx, model.NewsWinback)[0]
		cands, err := c.store.WinbackCandidates(ctx, days, now, FollowupFreshness)
		run.handle(ctx, model.NewsWinback, days, cands, err, func(f *store.FollowupCandidate) string {
			return fmt.Sprintf("%s:%s:%s:%d", model.NewsWinback, store.NormalizeEmail(f.Email), f.ProductID, f.At.Unix())
		})
	}
	if run.mailOK && c.FollowupEnabled(ctx, model.NewsRelease) {
		rels, err := c.store.ReleasesToAnnounce(ctx, now, ReleaseAnnounceWindow)
		if err != nil {
			c.logger.Error("follow-up: release lookup failed", "error", err)
		}
		for _, rel := range rels {
			if run.newsLeft <= 0 {
				break
			}
			cands, err := c.store.ReleaseRecipients(ctx, rel, audience, run.newsLeft)
			run.handle(ctx, model.NewsRelease, 0, cands, err, func(f *store.FollowupCandidate) string {
				return store.ReleaseDedupePrefix(rel.ID, rel.ProductID) + store.NormalizeEmail(f.Email)
			})
		}
	}
}

type followupRun struct {
	c        *ExpiryChecker
	now      time.Time
	mailOK   bool
	newsLeft int
	// hooks caches "does product P have a webhook for event E" per run.
	hooks map[string]bool
}

func (r *followupRun) hasHook(ctx context.Context, productID, event string) bool {
	k := productID + "\x00" + event
	if v, ok := r.hooks[k]; ok {
		return v
	}
	whs, err := r.c.store.FindWebhooksForEvent(ctx, productID, event)
	v := err == nil && len(whs) > 0
	r.hooks[k] = v
	return v
}

func (r *followupRun) handle(ctx context.Context, kind string, days int, cands []*store.FollowupCandidate, err error, key func(*store.FollowupCandidate) string) {
	c := r.c
	if err != nil {
		c.logger.Error("follow-up check failed", "kind", kind, "error", err)
		return
	}
	emailOn := r.mailOK && c.FollowupEnabled(ctx, kind)
	isNews := model.FollowupCategory(kind) == model.EmailCategoryNews
	for _, f := range cands {
		if ctx.Err() != nil {
			return
		}
		k := key(f)
		if event, ok := followupEvents[kind]; ok && r.hasHook(ctx, f.ProductID, event) {
			won, err := c.store.RecordFollowupWebhook(ctx, kind, k, f.LicenseID, f.ProductID, f.Email)
			if err != nil {
				c.logger.Warn("follow-up webhook not recorded", "kind", kind, "license_id", f.LicenseID, "error", err)
			} else if won {
				data := map[string]any{"license_id": f.LicenseID, "email": f.Email, "at": f.At.UTC()}
				switch kind {
				case model.FollowupNotInstalled:
					data["days"] = days
				case model.FollowupWentQuiet:
					data["quiet_days"] = f.QuietDays
				case model.FollowupInvitePending:
					data["seat_id"] = f.SeatID
					data["days"] = days
				}
				c.webhook.Dispatch(ctx, f.ProductID, followupEvents[kind], data)
			}
		}
		if !emailOn {
			continue
		}
		if isNews && r.newsLeft <= 0 {
			continue
		}
		// Already sent: most candidates are, on every run inside the
		// freshness window after the first. Checked before rendering
		// (the claim itself is still the insert below).
		if taken, err := c.store.FollowupKeyTaken(ctx, k); err != nil || taken {
			continue
		}
		d := r.data(ctx, kind, days, f)
		dk := k
		fu := &model.EmailFollowup{
			Kind: kind, DedupeKey: &dk, LicenseID: f.LicenseID, ProductID: f.ProductID,
			SeatID: f.SeatID, ReleaseID: f.ReleaseID, Email: f.Email,
		}
		subject, body, headers, err := c.email.RenderFollowup(ctx, kind, d)
		if err != nil {
			c.logger.Error("follow-up email not rendered", "kind", kind, "error", err)
			return
		}
		err = c.store.EnqueueFollowup(ctx, fu, f.Email, subject, body, headers)
		switch {
		case errors.Is(err, store.ErrFollowupAlreadySent):
		case err != nil:
			c.logger.Error("follow-up email not queued", "kind", kind, "license_id", f.LicenseID, "error", err)
		default:
			if isNews {
				r.newsLeft--
			}
			c.logger.Info("follow-up email queued", "kind", kind, "license_id", f.LicenseID)
		}
	}
}

// data fills a follow-up's template values.
func (r *followupRun) data(ctx context.Context, kind string, days int, f *store.FollowupCandidate) FollowupData {
	d := FollowupData{
		Product: f.ProductName, Plan: f.PlanName, Days: days, Version: f.Version,
		Category: model.FollowupCategory(kind), Email: f.Email, ProductID: f.ProductID,
	}
	if kind == model.FollowupWentQuiet {
		d.Days = int(r.now.Sub(f.At).Hours() / 24)
	}
	if p, err := r.c.store.FindProductByID(ctx, f.ProductID); err == nil && p != nil {
		d.DownloadURL = p.DownloadURL
	}
	if kind == model.FollowupInvitePending {
		d.InvitedAt = utcDate(f.At)
		if lic, err := r.c.store.FindLicenseByID(ctx, f.LicenseID); err == nil && lic != nil {
			d.Inviter = lic.Email
		}
	}
	return d
}

// ─── The activation-limit email (system email) ───

// LimitNotifier tells a licence's owner that an installation was refused
// at the licence's device limit: by email (switch
// email_notify_activation_limit_reached, on unless turned off) and by
// the activation.limit_reached event, each at most once per licence per
// LimitEmailWindow.
type LimitNotifier struct {
	store   *store.Store
	email   *EmailService
	webhook *WebhookService
	logger  *slog.Logger
}

func NewLimitNotifier(s *store.Store, email *EmailService, wh *WebhookService, logger *slog.Logger) *LimitNotifier {
	return &LimitNotifier{store: s, email: email, webhook: wh, logger: logger}
}

// SetLimitNotifier attaches the activation-limit notice. Without one
// (tests, tools) a refused activation notifies nobody, as before.
func (s *LicenseService) SetLimitNotifier(n *LimitNotifier) { s.limitNotifier = n }

// Notify runs off the request path with its own deadline: the customer's
// refused activation must not wait on, or fail because of, the notice.
func (n *LimitNotifier) Notify(lic *model.License, max int) {
	if n == nil || lic == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		n.notify(ctx, lic, max, time.Now())
	}()
}

func (n *LimitNotifier) notify(ctx context.Context, lic *model.License, max int, now time.Time) {
	product, plan := "", ""
	if lic.Product != nil {
		product = lic.Product.Name
	}
	if lic.Plan != nil {
		plan = lic.Plan.Name
	}
	bucket := now.Unix() / int64(LimitEmailWindow/time.Second)
	key := fmt.Sprintf("%s:%s:%d", model.FollowupLimitReached, lic.ID, bucket)
	if whs, err := n.store.FindWebhooksForEvent(ctx, lic.ProductID, model.EventActivationLimitReached); err == nil && len(whs) > 0 {
		if won, err := n.store.RecordFollowupWebhook(ctx, model.FollowupLimitReached, key, lic.ID, lic.ProductID, lic.Email); err == nil && won {
			n.webhook.Dispatch(ctx, lic.ProductID, model.EventActivationLimitReached, map[string]any{
				"license_id": lic.ID, "email": lic.Email, "max": max,
			})
		}
	}
	if n.email == nil || strings.TrimSpace(lic.Email) == "" || !n.email.NotifyEnabled(model.FollowupLimitReached) {
		return
	}
	if ok, err := n.email.Configured(); err != nil || !ok {
		return
	}
	subject, body, headers, err := n.email.RenderFollowup(ctx, model.FollowupLimitReached, FollowupData{Product: product, Plan: plan})
	if err != nil {
		n.logger.Warn("activation limit email not rendered", "license_id", lic.ID, "error", err)
		return
	}
	f := &model.EmailFollowup{Kind: model.FollowupLimitReached, LicenseID: lic.ID, ProductID: lic.ProductID, Email: lic.Email}
	err = n.store.EnqueueFollowupUnlessRecent(ctx, f, LimitEmailWindow, lic.Email, subject, body, headers)
	switch {
	case errors.Is(err, store.ErrFollowupAlreadySent):
	case err != nil:
		n.logger.Warn("activation limit email not queued", "license_id", lic.ID, "error", err)
	default:
		n.logger.Info("activation limit email queued", "license_id", lic.ID)
	}
}

// ─── Hand-sent follow-ups and the operator's checks ───

// ManualFollowup is an admin's request to send one follow-up now.
type ManualFollowup struct {
	Kind      string
	License   *model.License
	SeatID    string // invite_pending: which invite
	ReleaseID string // news_release: which release
	// Override sends despite the person's "no" (the admin confirmed the
	// warning). Never enough for win-back without a recorded yes.
	Override bool
	ActorID  string
}

// Follow-up refusal codes the admin screen explains.
var (
	ErrFollowupNotApplicable = errors.New("this email does not apply to this licence")
	ErrFollowupOptedOut      = errors.New("the customer turned these emails off")
	ErrFollowupNeedsYes      = errors.New("win-back needs a recorded yes")
)

// SendManualFollowup checks and queues one hand-sent follow-up. A
// hand-send ignores the automatic switches and the timing; it keeps the
// person's "no" unless overridden, and is still dropped at send time if
// the address changes.
func (c *ExpiryChecker) SendManualFollowup(ctx context.Context, m ManualFollowup) (*model.EmailFollowup, error) {
	lic := m.License
	if lic == nil || !model.IsFollowupKind(m.Kind) {
		return nil, ErrFollowupNotApplicable
	}
	to := lic.Email
	d := FollowupData{Category: model.FollowupCategory(m.Kind), ProductID: lic.ProductID}
	if lic.Product != nil {
		d.Product, d.DownloadURL = lic.Product.Name, lic.Product.DownloadURL
	}
	if lic.Plan != nil {
		d.Plan = lic.Plan.Name
	}
	facts, err := c.store.LicenseFollowupFacts(ctx, lic.ID)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	switch m.Kind {
	case model.FollowupNotInstalled:
		if !facts.Installable || facts.FirstActivatedAt != nil {
			return nil, ErrFollowupNotApplicable
		}
		d.Days = int(now.Sub(lic.CreatedAt).Hours() / 24)
	case model.FollowupWentQuiet:
		if facts.Activations == 0 || facts.NewestCheckIn == nil {
			return nil, ErrFollowupNotApplicable
		}
		d.Days = int(now.Sub(*facts.NewestCheckIn).Hours() / 24)
	case model.FollowupLimitReached:
		if facts.MaxActivations <= 0 || facts.Activations < facts.MaxActivations {
			return nil, ErrFollowupNotApplicable
		}
	case model.FollowupInvitePending:
		invites, err := c.store.ListPendingInvites(ctx, lic.ID)
		if err != nil {
			return nil, err
		}
		var inv *store.PendingInvite
		for _, i := range invites {
			if i.SeatID == m.SeatID {
				inv = i
			}
		}
		if inv == nil {
			return nil, ErrFollowupNotApplicable
		}
		to, d.InvitedAt, d.Inviter = inv.Email, utcDate(inv.InvitedAt), lic.Email
	case model.NewsUpgrade:
		if !facts.SelfSignup || facts.Paid {
			return nil, ErrFollowupNotApplicable
		}
		if facts.FirstActivatedAt != nil {
			d.Days = int(now.Sub(*facts.FirstActivatedAt).Hours() / 24)
		}
	case model.NewsWinback:
		if facts.EndedAt == nil {
			return nil, ErrFollowupNotApplicable
		}
		d.Days = int(now.Sub(*facts.EndedAt).Hours() / 24)
	case model.NewsRelease:
		rels, err := c.store.ListStableReleases(ctx, lic.ProductID, 50)
		if err != nil {
			return nil, err
		}
		for _, r := range rels {
			if r.ID == m.ReleaseID {
				d.Version = r.Version
			}
		}
		if d.Version == "" {
			return nil, ErrFollowupNotApplicable
		}
	}
	if strings.TrimSpace(to) == "" {
		return nil, ErrFollowupNotApplicable
	}
	d.Email = to
	override := false
	if d.Category != "" {
		p, err := c.store.GetEmailPreference(ctx, to, lic.ProductID, d.Category)
		if err != nil {
			return nil, err
		}
		if m.Kind == model.NewsWinback && (p == nil || p.State != "yes") {
			return nil, ErrFollowupNeedsYes
		}
		if p != nil && p.State == "no" {
			if !m.Override {
				return nil, ErrFollowupOptedOut
			}
			override = true
		}
	}
	subject, body, headers, err := c.email.RenderFollowup(ctx, m.Kind, d)
	if err != nil {
		return nil, err
	}
	f := &model.EmailFollowup{
		Kind: m.Kind, LicenseID: lic.ID, ProductID: lic.ProductID, SeatID: m.SeatID, ReleaseID: m.ReleaseID,
		Email: to, Manual: true, Override: override, ActorID: m.ActorID,
	}
	if m.Kind != model.FollowupInvitePending {
		f.SeatID = ""
	}
	if m.Kind != model.NewsRelease {
		f.ReleaseID = ""
	}
	if err := c.store.EnqueueFollowup(ctx, f, to, subject, body, headers); err != nil {
		return nil, err
	}
	return f, nil
}

// FollowupReach answers "who would get this email if it were switched
// on now": how many people, and the first few addresses.
func (c *ExpiryChecker) FollowupReach(ctx context.Context, kind string, sample int) (int, []string, error) {
	now := time.Now()
	var all []*store.FollowupCandidate
	add := func(cands []*store.FollowupCandidate, err error, key func(*store.FollowupCandidate) string) error {
		if err != nil {
			return err
		}
		for _, f := range cands {
			if taken, err := c.store.FollowupKeyTaken(ctx, key(f)); err == nil && !taken {
				all = append(all, f)
			}
		}
		return nil
	}
	audience := NewsAudience(ctx, c.store)
	var err error
	switch kind {
	case model.FollowupNotInstalled:
		for _, days := range c.followupDays(ctx, kind) {
			cands, ferr := c.store.NotInstalledCandidates(ctx, days, now, FollowupFreshness)
			if err = add(cands, ferr, func(f *store.FollowupCandidate) string {
				return fmt.Sprintf("%s:%s:%d", kind, f.LicenseID, days)
			}); err != nil {
				break
			}
		}
	case model.FollowupWentQuiet:
		cands, ferr := c.store.WentQuietCandidates(ctx, c.followupDays(ctx, kind)[0], now, FollowupFreshness)
		err = add(cands, ferr, func(f *store.FollowupCandidate) string {
			return fmt.Sprintf("%s:%s:%d", kind, f.LicenseID, f.At.Unix())
		})
	case model.FollowupInvitePending:
		cands, ferr := c.store.InvitePendingCandidates(ctx, c.followupDays(ctx, kind)[0], now, FollowupFreshness)
		err = add(cands, ferr, func(f *store.FollowupCandidate) string {
			return fmt.Sprintf("%s:%s:%d", kind, f.SeatID, f.At.Unix())
		})
	case model.NewsUpgrade:
		cands, ferr := c.store.UpgradeCandidates(ctx, c.followupDays(ctx, kind)[0], audience, now, FollowupFreshness)
		err = add(cands, ferr, func(f *store.FollowupCandidate) string {
			return fmt.Sprintf("%s:%s:%s", kind, store.NormalizeEmail(f.Email), f.ProductID)
		})
	case model.NewsWinback:
		cands, ferr := c.store.WinbackCandidates(ctx, c.followupDays(ctx, kind)[0], now, FollowupFreshness)
		err = add(cands, ferr, func(f *store.FollowupCandidate) string {
			return fmt.Sprintf("%s:%s:%s:%d", kind, store.NormalizeEmail(f.Email), f.ProductID, f.At.Unix())
		})
	case model.NewsRelease:
		rels, rerr := c.store.ReleasesToAnnounce(ctx, now, ReleaseAnnounceWindow)
		if rerr != nil {
			return 0, nil, rerr
		}
		for _, rel := range rels {
			cands, ferr := c.store.ReleaseRecipients(ctx, rel, audience, 100000)
			if err = add(cands, ferr, func(f *store.FollowupCandidate) string {
				return store.ReleaseDedupePrefix(rel.ID, rel.ProductID) + store.NormalizeEmail(f.Email)
			}); err != nil {
				break
			}
		}
	default:
		return 0, nil, ErrFollowupNotApplicable
	}
	if err != nil {
		return 0, nil, err
	}
	seen := map[string]bool{}
	var emails []string
	for _, f := range all {
		e := store.NormalizeEmail(f.Email)
		if !seen[e] {
			seen[e] = true
			if len(emails) < sample {
				emails = append(emails, e)
			}
		}
	}
	return len(seen), emails, nil
}

// SendFollowupTest mails the admin a copy of one follow-up with sample
// values, so the wording can be checked before it is switched on.
func (c *ExpiryChecker) SendFollowupTest(ctx context.Context, kind, to string) error {
	if !model.IsFollowupKind(kind) {
		return ErrFollowupNotApplicable
	}
	d := FollowupData{
		Product: "Sample Product", Plan: "Free", Days: 10, Version: "1.2.3", InvitedAt: utcDate(time.Now()),
		Inviter: "owner@example.com", DownloadURL: "https://example.com/download",
	}
	subject, body, _, err := c.email.RenderFollowup(ctx, kind, d)
	if err != nil {
		return err
	}
	return c.email.Send(to, "[Test] "+subject, body)
}
