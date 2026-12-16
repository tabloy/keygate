package service

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"time"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// Lifecycle signals are webhook events about what a customer has not
// done yet: never activated the licence, stopped using it, left a team
// invitation unanswered. Keygate does not mail anyone about them; an
// install that wants to follow up does so from its own tools.
//
// Each goes out once per licence (per invitation, per quiet period),
// and only to products with a webhook listening: the notifications row
// that dedupes the expiry reminders dedupes these too, so every replica
// can run the sweep.
const (
	notActivatedDays  = 7
	wentQuietMinDays  = 30
	invitePendingDays = 3
	signalFreshness   = 48 * time.Hour
	limitSignalEvery  = 7 * 24 * time.Hour
	limitReachedEmail = "activation_limit_reached"
	signalTagPrefix   = "signal_"
	limitReachedTag   = signalTagPrefix + "limit_reached_"
)

// SendLifecycleSignals sends the time-based lifecycle events that are
// due. A moment counts only within signalFreshness of when it fell, so
// an install that adds a webhook, or upgrades to this version, is not
// sent one event for every old licence.
func (c *ExpiryChecker) SendLifecycleSignals(ctx context.Context) {
	if c.webhook == nil {
		return
	}
	now := time.Now()
	listening := map[string]bool{}
	hears := func(productID, event string) bool {
		k := productID + " " + event
		if v, ok := listening[k]; ok {
			return v
		}
		v, err := c.store.HasWebhookFor(ctx, productID, event)
		if err != nil {
			c.logger.Error("lifecycle signal: webhook lookup failed", "product_id", productID, "error", err)
		}
		listening[k] = v
		return v
	}

	if list, err := c.store.NotActivatedCandidates(ctx, notActivatedDays, now, signalFreshness); err != nil {
		c.logger.Error("lifecycle signal: not-activated query failed", "error", err)
	} else {
		for _, l := range list {
			if hears(l.ProductID, model.EventLicenseNotActivated) {
				c.sendSignal(ctx, l, model.EventLicenseNotActivated, signalTagPrefix+"not_activated", map[string]any{
					"license_id": l.LicenseID, "email": l.Email, "created_at": l.At, "days": notActivatedDays,
				})
			}
		}
	}

	if list, err := c.store.WentQuietCandidates(ctx, wentQuietMinDays, now, signalFreshness); err != nil {
		c.logger.Error("lifecycle signal: went-quiet query failed", "error", err)
	} else {
		for _, l := range list {
			if !hears(l.ProductID, model.EventActivationWentQuiet) {
				continue
			}
			// Removing the newest device moves the newest check-in back
			// and so makes a new tag for the same quiet spell. A real new
			// spell needs a check-in after the last event and then
			// wentQuietMinDays of silence, so one sent more recently
			// means this spell was told already.
			told, err := c.store.NotifiedSince(ctx, l.LicenseID, signalTagPrefix+"went_quiet_", now.Add(-wentQuietMinDays*24*time.Hour))
			if err != nil {
				c.logger.Error("lifecycle signal: went-quiet lookup failed", "license_id", l.LicenseID, "error", err)
				continue
			}
			if told {
				continue
			}
			// The newest check-in names the quiet period: a licence that
			// comes back and goes quiet again is signalled again.
			c.sendSignal(ctx, l, model.EventActivationWentQuiet, signalTagPrefix+"went_quiet_"+l.At.UTC().Format(time.RFC3339), map[string]any{
				"license_id": l.LicenseID, "email": l.Email, "last_seen_at": l.At, "days": l.QuietDays,
			})
		}
	}

	if list, err := c.store.InvitePendingCandidates(ctx, invitePendingDays, now, signalFreshness); err != nil {
		c.logger.Error("lifecycle signal: invite-pending query failed", "error", err)
	} else {
		for _, l := range list {
			if hears(l.ProductID, model.EventSeatInvitePending) {
				// Sending an invitation again restarts it, so the send
				// time is part of the tag.
				c.sendSignal(ctx, l, model.EventSeatInvitePending, signalTagPrefix+"invite_pending_"+l.SeatID+"_"+strconv.FormatInt(l.At.Unix(), 10), map[string]any{
					"license_id": l.LicenseID, "seat_id": l.SeatID, "email": l.Email,
					"invited_at": l.At, "invite_expires_at": l.ExpiresAt,
				})
			}
		}
	}
}

// sendSignal claims (license, tag), sends the event and closes the
// claim. A failed send hands the claim back for the next run.
func (c *ExpiryChecker) sendSignal(ctx context.Context, l *store.SignalCandidate, event, tag string, data map[string]any) {
	token, err := c.store.ClaimNotification(ctx, l.LicenseID, tag)
	if err != nil {
		c.logger.Error("lifecycle signal claim failed", "event", event, "license_id", l.LicenseID, "error", err)
		return
	}
	if token == "" {
		return
	}
	if err := c.webhook.DispatchWithLog(ctx, l.ProductID, event, data); err != nil {
		c.logger.Error("lifecycle signal not sent", "event", event, "license_id", l.LicenseID, "error", err)
		if rerr := c.store.ReleaseNotification(ctx, token); rerr != nil {
			c.logger.Error("lifecycle signal claim not released", "event", event, "license_id", l.LicenseID, "error", rerr)
		}
		return
	}
	// Nothing to queue: this only marks the claim done.
	if err := c.store.EnqueueEmailAndCloseNotification(ctx, "", "", "", token); err != nil && !errors.Is(err, store.ErrNotificationClaimLost) {
		c.logger.Error("lifecycle signal claim not closed", "event", event, "license_id", l.LicenseID, "error", err)
	}
}

// NotifyLimitReached tells the install (activation.limit_reached) and,
// if that email is switched on, the customer that a device was turned
// away because the licence is on all the devices it allows (seatID: the
// member whose key was refused, if any; the email goes to the owner,
// who manages the devices). Each goes
// out at most once per licence a week, under its own claim: a client
// that retries is not a stream of events, and a mail that bounces and
// is retried does not send the event again. With no listener and the
// email off, nothing is recorded. A plan that allows no devices at all
// refuses every activation; that is not a limit being reached.
//
// Package-level, not a LicenseService method, because the identical
// "every slot this licence allows is in use" condition is also reached
// by FloatingService.CheckOut (a floating/concurrent-seat plan's own
// session cap) -- lifecycle signals isn't specific to which kind of
// limit was hit, so both call this with their own store/logger/webhook
// dependencies instead of only the device-bound activation path having
// it.
func notifyLimitReached(ctx context.Context, st *store.Store, logger *slog.Logger, webhook *WebhookService, email *EmailService, lic *model.License, seatID string, max, current int) {
	if max <= 0 {
		return
	}
	week := strconv.FormatInt(time.Now().Unix()/int64(limitSignalEvery/time.Second), 10)
	hook, err := st.HasWebhookFor(ctx, lic.ProductID, model.EventActivationLimitReached)
	if err != nil {
		logger.Error("activation limit signal: webhook lookup failed", "license_id", lic.ID, "error", err)
	}
	if hook {
		if token := claimLimit(ctx, st, logger, lic, limitReachedTag+"hook_", week); token != "" {
			data := map[string]any{"license_id": lic.ID, "email": lic.Email, "max": max, "current": current}
			if seatID != "" {
				data["seat_id"] = seatID // a member's key was refused
			}
			webhook.Dispatch(ctx, lic.ProductID, model.EventActivationLimitReached, data)
			closeLimit(ctx, st, logger, lic, token, "", "", "")
		}
	}

	if email == nil || lic.Email == "" || !email.NotifyEnabled(limitReachedEmail) {
		return
	}
	if configured, err := email.Configured(); err != nil || !configured {
		return
	}
	if token := claimLimit(ctx, st, logger, lic, limitReachedTag+"email_", week); token != "" {
		product := ""
		if lic.Product != nil {
			product = lic.Product.Name
		}
		subject, body := email.RenderActivationLimitReached(product, max)
		closeLimit(ctx, st, logger, lic, token, lic.Email, subject, body)
	}
}

// NotifyLimitReached tells the install (activation.limit_reached) and,
// if that email is switched on, the customer that a device was turned
// away because the licence is on all the devices it allows. See
// notifyLimitReached for the shared body.
func (s *LicenseService) NotifyLimitReached(ctx context.Context, lic *model.License, seatID string, max, current int) {
	notifyLimitReached(ctx, s.store, s.logger, s.webhook, s.email, lic, seatID, max, current)
}

// claimLimit claims this week's notice of one kind (prefix). The tag's
// week is a fixed bucket, so the one sent in the bucket before is
// looked for too: two refusals either side of a bucket edge are still
// one notice. A mail that failed for good leaves its row reopened; it
// is not tried again before the next week, so a bouncing address is not
// mailed on every refusal.
func claimLimit(ctx context.Context, st *store.Store, logger *slog.Logger, lic *model.License, prefix, week string) string {
	if taken, err := st.NoticeTaken(ctx, lic.ID, prefix+week, prefix, time.Now().Add(-limitSignalEvery)); err != nil || taken {
		if err != nil {
			logger.Error("activation limit lookup failed", "license_id", lic.ID, "error", err)
		}
		return ""
	}
	token, err := st.ClaimNotification(ctx, lic.ID, prefix+week)
	if err != nil {
		logger.Error("activation limit claim failed", "license_id", lic.ID, "error", err)
	}
	return token
}

// closeLimit queues the mail, if any, and closes the claim; a failure
// hands the claim back for the next refusal.
func closeLimit(ctx context.Context, st *store.Store, logger *slog.Logger, lic *model.License, token, to, subject, body string) {
	switch err := st.EnqueueEmailAndCloseNotification(ctx, to, subject, body, token); {
	case err == nil, errors.Is(err, store.ErrNotificationClaimLost):
	default:
		logger.Error("activation limit notice not recorded", "license_id", lic.ID, "error", err)
		if to == "" {
			// The event already went: keep the claim, whose row stops
			// another this week, rather than send the event again.
			return
		}
		if rerr := st.ReleaseNotification(ctx, token); rerr != nil {
			logger.Error("activation limit claim not released", "license_id", lic.ID, "error", rerr)
		}
	}
}
