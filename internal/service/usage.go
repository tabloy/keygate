package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/apperr"
)

// quotaRemaining is what is left of a quota: -1 when it is unlimited (limit
// 0), and never below 0 otherwise, so usage past a limit that was lowered
// afterwards cannot read as unlimited.
func quotaRemaining(limit, used int64) int64 {
	if limit == 0 {
		return -1
	}
	return max(limit-used, 0)
}

// quotaLimit reads a quota entitlement's limit. A value that is not a
// whole number, or is negative, is an error, not a limit: 0 or less
// means unlimited where the limit is enforced. The admin API has refused
// such values since v0.1.6, but one stored before that (the field was
// free text) or written straight to the database may still be there,
// and it must not grant unlimited usage.
func quotaLimit(e *model.Entitlement) (int64, error) {
	n, err := strconv.ParseInt(e.Value, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("quota %q has value %q, which is not a whole number of 0 or more", e.Feature, e.Value)
	}
	return n, nil
}

// usageCounterReader is the one store read periodUsage needs.
type usageCounterReader interface {
	GetUsageCounter(ctx context.Context, licenseID, feature, period, periodKey string) (*model.UsageCounter, error)
}

// periodUsage is how much of a quota a license has used in a period.
// No counter row yet means nothing used. Any other read failure is
// returned: reading it as zero would report the whole quota as still
// available to a customer who may already have used it up.
func periodUsage(ctx context.Context, r usageCounterReader, licenseID, feature, period, periodKey string) (int64, error) {
	counter, err := r.GetUsageCounter(ctx, licenseID, feature, period, periodKey)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("read usage counter for %q: %w", feature, err)
	}
	return counter.Used, nil
}

type UsageService struct {
	store            *store.Store
	webhook          *WebhookService
	email            *EmailService
	logger           *slog.Logger
	warningThreshold float64
}

func NewUsageService(s *store.Store, wh *WebhookService, em *EmailService, logger *slog.Logger, warningThreshold float64) *UsageService {
	return &UsageService{store: s, webhook: wh, email: em, logger: logger, warningThreshold: warningThreshold}
}

type RecordUsageInput struct {
	LicenseKey string
	Feature    string
	Quantity   int64
	Metadata   map[string]any
	ProductID  string
	IPAddress  string
}

type RecordUsageResult struct {
	Accepted  bool   `json:"accepted"`
	Used      int64  `json:"used"`
	Limit     int64  `json:"limit"`
	Remaining int64  `json:"remaining"`
	Period    string `json:"period"`
	PeriodKey string `json:"period_key"`
}

func (s *UsageService) RecordUsage(ctx context.Context, in RecordUsageInput) (*RecordUsageResult, error) {
	if in.Quantity <= 0 {
		in.Quantity = 1
	}

	// Public SDK endpoint: collapse every "license unavailable"
	// condition into 404 LICENSE_NOT_FOUND. A leaked "exists but
	// suspended" would let attackers probe key validity on an endpoint
	// that, being polled, does not count failed keys.
	lic, err := loadLicenseForSDK(ctx, s.store, in.LicenseKey, in.ProductID, "", true)
	if err != nil {
		return nil, err
	}

	quota, err := s.quotaFor(ctx, lic, in.Feature)
	if err != nil {
		return nil, apperr.Internal(err)
	}
	if quota == nil {
		return nil, apperr.New(400, "NO_QUOTA", "no quota entitlement found for feature: "+in.Feature)
	}

	limit, err := quotaLimit(quota)
	if err != nil {
		return nil, apperr.Internal(err)
	}
	period := quota.QuotaPeriod
	if period == "" {
		period = "monthly"
	}
	periodKey := store.CurrentPeriodKey(period)

	// Atomically check limit and increment in a single transaction to prevent race conditions.
	// This ensures two concurrent requests cannot both pass the limit check.
	updated, accepted, err := s.store.IncrementUsageCounterWithLimit(ctx, lic.ID, in.Feature, period, periodKey, in.Quantity, limit)
	if errors.Is(err, store.ErrUsageQuantityTooLarge) {
		return nil, apperr.New(400, "INVALID_INPUT", "quantity too large")
	}
	if err != nil {
		return nil, apperr.Internal(err)
	}

	if !accepted {
		currentUsed := updated.Used
		if err := s.webhook.DispatchWithLog(ctx, lic.ProductID, model.EventQuotaExceeded, map[string]any{
			"license_id": lic.ID, "feature": in.Feature, "used": currentUsed, "limit": limit,
		}); err != nil {
			s.logger.Error("webhook dispatch failed", "event", model.EventQuotaExceeded, "error", err)
		}
		return nil, apperr.WithDetails(
			apperr.New(429, "QUOTA_EXCEEDED", "usage quota exceeded for "+in.Feature),
			map[string]any{"used": currentUsed, "limit": limit, "period": period},
		)
	}

	// Detached from ctx from here on: the quota counter above has
	// already committed, charging this call against the customer's
	// quota. A client that disconnects right as that commit lands
	// cancels ctx, and canceling these two writes with it would charge
	// the quota while silently dropping the usage event and, worse,
	// the Stripe meter row — under-billing, not the "transient blip"
	// a log line suggests. Nothing here waits on the client any more,
	// so there is nothing to gain from letting its disconnect cut
	// these off.
	writeCtx := context.WithoutCancel(ctx)

	event := &model.UsageEvent{
		LicenseID: lic.ID,
		Feature:   in.Feature,
		Quantity:  in.Quantity,
		Metadata:  in.Metadata,
		IPAddress: in.IPAddress,
	}
	if err := s.store.RecordUsageEvent(writeCtx, event); err != nil {
		s.logger.Error("failed to record usage event", "error", err)
	}

	// Stripe metered-billing: when this entitlement is wired to a
	// Stripe meter, enqueue a meter-event row carrying the delta
	// from THIS call. The background MeteredBillingSync job pushes
	// rows to Stripe's Billing Meter API; pushing absolutes here
	// would double-count because Stripe accumulates server-side.
	//
	// Best-effort: a failure here doesn't roll back the in-Keygate
	// accounting (we'd rather over-grant than under-bill on a
	// transient blip; the next RecordUsage isn't affected).
	//
	// The row keeps the meter and customer it is recorded against, so
	// an edit to the entitlement or the license before it syncs bills
	// later usage differently, not this.
	if quota.StripeMeterEventName != "" {
		if err := s.store.InsertMeteredEvent(writeCtx, lic.ID, in.Feature, periodKey, quota.StripeMeterEventName, lic.StripeCustomerID, in.Quantity); err != nil {
			s.logger.Error("metered enqueue failed", "license_id", lic.ID, "feature", in.Feature, "error", err)
		}
	}

	newUsed := updated.Used
	remaining := quotaRemaining(limit, newUsed)

	if limit > 0 && s.warningThreshold > 0 {
		ratio := float64(newUsed) / float64(limit)
		prevUsed := newUsed - in.Quantity
		prevRatio := float64(prevUsed) / float64(limit)
		// Fire warning ONCE per crossing: previous reading was under
		// threshold, current crosses it.
		if ratio >= s.warningThreshold && prevRatio < s.warningThreshold {
			// The usage counter above has already committed, and every
			// later reading starts above the threshold: these two
			// notifications are the only record of this crossing there
			// will ever be. They are written under writeContext rather
			// than the request's ctx so a client that disconnects
			// mid-request cannot cancel them away — losing one to that
			// is the same permanent loss this whole path avoids.
			notifyCtx, cancelNotify := writeContext(ctx)
			defer cancelNotify()

			if err := s.webhook.DispatchWithLog(notifyCtx, lic.ProductID, model.EventQuotaWarning, map[string]any{
				"license_id": lic.ID, "feature": in.Feature, "used": newUsed, "limit": limit, "threshold": s.warningThreshold,
			}); err != nil {
				s.logger.Error("webhook dispatch failed", "event", model.EventQuotaWarning, "error", err)
			}
			if s.email != nil && lic.Email != "" {
				productName := ""
				if lic.Product != nil {
					productName = lic.Product.Name
				}
				if err := s.email.QueueQuotaWarning(notifyCtx, lic.Email, productName, in.Feature, newUsed, limit, int(ratio*100)); err != nil {
					s.logger.Error("quota warning email enqueue failed", "license_id", lic.ID, "feature", in.Feature, "error", err)
				}
			}
		}
	}

	s.logger.Info("usage recorded", "license_id", lic.ID, "feature", in.Feature, "quantity", in.Quantity, "used", newUsed)

	return &RecordUsageResult{
		Accepted:  true,
		Used:      newUsed,
		Limit:     limit,
		Remaining: remaining,
		Period:    period,
		PeriodKey: periodKey,
	}, nil
}

// quotaFor is the quota enforced for a feature: the plan's, or an
// enabled addon's, which replaces the plan's for the same feature.
// RecordUsage and GetQuotaStatus both read it, so the status always
// describes the limit and period that usage is counted against.
func (s *UsageService) quotaFor(ctx context.Context, lic *model.License, feature string) (*model.Entitlement, error) {
	ents, err := LicenseFeatures(ctx, s.store, lic)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		if e.Feature == feature && e.ValueType == "quota" {
			return e, nil
		}
	}
	return nil, nil
}

type QuotaStatus struct {
	Feature   string `json:"feature"`
	Used      int64  `json:"used"`
	Limit     int64  `json:"limit"`
	Remaining int64  `json:"remaining"`
	Period    string `json:"period"`
	PeriodKey string `json:"period_key"`
}

func (s *UsageService) GetQuotaStatus(ctx context.Context, licenseKey, feature, productID string) (*QuotaStatus, error) {
	lic, err := loadLicenseForSDK(ctx, s.store, licenseKey, productID, "", true)
	if err != nil {
		return nil, err
	}

	quota, err := s.quotaFor(ctx, lic, feature)
	if err != nil {
		return nil, apperr.Internal(err)
	}
	if quota == nil {
		return nil, apperr.NotFound("QUOTA", feature)
	}

	limit, err := quotaLimit(quota)
	if err != nil {
		return nil, apperr.Internal(err)
	}
	period := quota.QuotaPeriod
	if period == "" {
		period = "monthly"
	}
	periodKey := store.CurrentPeriodKey(period)

	used, err := periodUsage(ctx, s.store, lic.ID, feature, period, periodKey)
	if err != nil {
		return nil, apperr.Internal(err)
	}

	remaining := quotaRemaining(limit, used)

	return &QuotaStatus{
		Feature:   feature,
		Used:      used,
		Limit:     limit,
		Remaining: remaining,
		Period:    period,
		PeriodKey: periodKey,
	}, nil
}
