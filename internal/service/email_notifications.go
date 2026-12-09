package service

import (
	"context"
	"database/sql"
	"errors"
)

// ToggleableEmails lists the automated customer emails an admin may turn
// off (issue #36), in the order the dashboard shows them. Each is stored
// as the setting "email_notify_<kind>"; only the value "false" turns it
// off, so an install that never touched the setting sends everything as
// before. The exceptions are DefaultOffEmails, which only "true" turns on.
//
// Deliberately absent, because they always go out:
//   - login codes (OTP), admin and seat invites — without them nobody
//     can get in;
//   - the license delivery email (license_created) — it carries what the
//     customer just bought;
//   - anything an admin sends on purpose, such as "resend license email".
//
// Several of them have a matching webhook event (license.expired,
// license.suspended, license.canceled, plan.changed, the payment events,
// quota.warning, activation.limit_reached), so an install that turns one off can send its own
// mail from that event instead. The reminders have no event.
var ToggleableEmails = []string{
	// Reminders
	"license_expiring",
	"renewal_reminder",
	"updates_ending",
	"trial_ending",
	// License status changes
	"license_expired",
	"trial_expired", // also a trial moved to its fallback plan
	"license_suspended",
	"subscription_canceled",
	"plan_changed",
	// Billing
	"payment_failed", // also covers the follow-up dunning reminders
	"payment_recovered",
	"payment_action_required",
	// Usage and account
	"quota_warning",
	limitReachedEmail, // off unless turned on (DefaultOffEmails)
	"welcome",
}

// DefaultOffEmails are the switchable emails an install has never sent
// before they were added: they stay off until an admin turns them on
// ("true"), so upgrading does not start new mail to customers.
var DefaultOffEmails = map[string]bool{limitReachedEmail: true}

// NotifySettingKey is the setting that holds kind's on/off switch.
func NotifySettingKey(kind string) string { return "email_notify_" + kind }

// NotifyEnabled reports whether the automated email of the given kind
// should be sent. A read failure answers the email's default: dropping
// a customer's mail because the settings table hiccuped is the worse
// mistake, but neither should it start mail that was never turned on.
func (s *EmailService) NotifyEnabled(kind string) bool {
	if s == nil || s.store == nil {
		return true
	}
	v, err := s.store.GetSetting(context.Background(), NotifySettingKey(kind))
	if errors.Is(err, sql.ErrNoRows) {
		return !DefaultOffEmails[kind]
	}
	if err != nil {
		s.logger.Warn("email notification setting unreadable; using its default", "kind", kind, "error", err)
		return !DefaultOffEmails[kind]
	}
	if DefaultOffEmails[kind] {
		return v == "true"
	}
	return v != "false"
}

// skipDisabled logs and reports true when kind is switched off.
func (s *EmailService) skipDisabled(kind, to string) bool {
	if to == "" {
		return true // no one to tell (a keyless trial has no email)
	}
	if s.NotifyEnabled(kind) {
		return false
	}
	s.logger.Info("email not sent: turned off in settings", "kind", kind, "to", to)
	return true
}
