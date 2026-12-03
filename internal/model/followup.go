package model

import "time"

// Follow-up email kinds: mail that reacts to what a customer does
// rather than to a date. The value is also the email template key and
// the stem of the kind's settings.
const (
	FollowupNotInstalled  = "followup_not_installed"
	FollowupWentQuiet     = "followup_went_quiet"
	FollowupInvitePending = "followup_invite_pending"
	// FollowupLimitReached is a system email, switched like the welcome
	// email (ToggleableEmails, on unless turned off); customers cannot
	// stop it, since it is about their own licence.
	FollowupLimitReached = "activation_limit_reached"
	NewsUpgrade          = "news_upgrade"
	NewsWinback          = "news_winback"
	NewsRelease          = "news_release"
)

// Email preference categories.
const (
	EmailCategoryNews      = "news"
	EmailCategoryReminders = "reminders"
)

// FollowupKinds lists every follow-up kind, in the order the admin
// shows them.
var FollowupKinds = []string{
	FollowupNotInstalled, FollowupWentQuiet, FollowupInvitePending, FollowupLimitReached,
	NewsUpgrade, NewsWinback, NewsRelease,
}

// AutoFollowupKinds are the kinds the hourly sweep sends, each behind
// its own switch that is off until an admin turns it on.
var AutoFollowupKinds = []string{
	FollowupNotInstalled, FollowupWentQuiet, FollowupInvitePending,
	NewsUpgrade, NewsWinback, NewsRelease,
}

// FollowupCategory is the preference a kind answers to: news, reminders,
// or "" for the limit email, which no preference stops.
func FollowupCategory(kind string) string {
	switch kind {
	case NewsUpgrade, NewsWinback, NewsRelease:
		return EmailCategoryNews
	case FollowupNotInstalled, FollowupWentQuiet, FollowupInvitePending:
		return EmailCategoryReminders
	}
	return ""
}

// IsFollowupKind reports whether kind is a follow-up kind.
func IsFollowupKind(kind string) bool {
	for _, k := range FollowupKinds {
		if k == kind {
			return true
		}
	}
	return false
}

// EmailPreference is one person's answer for one product and category:
// "yes" (consent) or "no" (refused or unsubscribed). No row means never
// asked.
type EmailPreference struct {
	Email     string    `bun:"email,pk" json:"email"`
	ProductID string    `bun:"product_id,pk" json:"product_id"`
	Category  string    `bun:"category,pk" json:"category"`
	State     string    `bun:"state" json:"state"`
	Source    string    `bun:"source" json:"source"`
	SetAt     time.Time `bun:"set_at" json:"set_at"`
	// What an unsubscribe link replaced, for its undo; not shown.
	PreviousState string `bun:"previous_state" json:"-"`
}

// Email follow-up statuses.
const (
	FollowupQueued  = "queued"
	FollowupSent    = "sent"
	FollowupDropped = "dropped"
	FollowupFailed  = "failed"
)

// EmailFollowup records one follow-up: an automatic one (DedupeKey set,
// which makes the row the once-only claim), a hand-sent one (Manual),
// or a webhook event (Channel "webhook").
type EmailFollowup struct {
	ID        string    `bun:"id,pk" json:"id"`
	Kind      string    `bun:"kind" json:"kind"`
	Channel   string    `bun:"channel" json:"channel"`
	DedupeKey *string   `bun:"dedupe_key" json:"-"`
	LicenseID string    `bun:"license_id,nullzero" json:"license_id,omitempty"`
	ProductID string    `bun:"product_id,nullzero" json:"product_id,omitempty"`
	SeatID    string    `bun:"seat_id,nullzero" json:"seat_id,omitempty"`
	ReleaseID string    `bun:"release_id,nullzero" json:"release_id,omitempty"`
	Email     string    `bun:"email" json:"email"`
	Manual    bool      `bun:"manual" json:"manual"`
	Override  bool      `bun:"override" json:"override"`
	ActorID   string    `bun:"actor_id" json:"actor_id,omitempty"`
	Status    string    `bun:"status" json:"status"`
	Reason    string    `bun:"reason" json:"reason,omitempty"`
	CreatedAt time.Time `bun:"created_at" json:"created_at"`
	UpdatedAt time.Time `bun:"updated_at" json:"updated_at"`
}
