package handler

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/uptrace/bun"

	"github.com/tabloy/keygate/internal/license"
	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/service"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/apperr"
	"github.com/tabloy/keygate/pkg/response"
)

type AdminHandler struct {
	Store   *store.Store
	Webhook *service.WebhookService
	Email   *service.EmailService
	Expiry  *service.ExpiryChecker
	Metered *service.MeteredBillingSyncer
	// Seats removes a licence's seats for the admin as the owner would
	// in the portal: one path for webhooks and audit.
	Seats *service.SeatService
	// FeedURLTTL is how long a presigned artifact URL inside a public
	// update feed stays usable (STORAGE_FEED_URL_TTL). Gating a
	// product's feeds does not reach links already handed out, so an
	// update period may only be configured once they have expired —
	// this is what that wait is measured against. Lower it and the
	// wait shortens, but only for links signed from then on: after
	// lowering it, leave the maintenance features off until the
	// longer-lived links are gone.
	FeedURLTTL time.Duration
	// SubscriptionEnded reports whether Stripe is finished with a
	// subscription — cancelled, expired, or gone from Stripe
	// altogether. Wired in main from the payment package so this
	// handler keeps its distance from the Stripe SDK; nil on installs
	// without Stripe, where there is nothing to confirm against.
	SubscriptionEnded func(ctx context.Context, subscriptionID string) (bool, error)
	// CancelSubscription cancels a licence's Stripe subscription for
	// RefundLicense, reverting the licence to its free plan when an
	// upgrade put it on that subscription (reverted true). Wired in
	// main like SubscriptionEnded, and nil without Stripe.
	CancelSubscription func(ctx context.Context, lic *model.License) (reverted bool, err error)
	// FollowSubscription reads a licence's Stripe subscription before
	// ReinstateLicense lifts an operator's suspension, and returns what
	// writes the subscription's state to the licence once it is lifted:
	// Stripe's changes were refused while it was suspended. Wired in
	// main like SubscriptionEnded, and nil without Stripe.
	FollowSubscription func(ctx context.Context, lic *model.License) (func(context.Context) error, error)
	// beforeCutoffWrite runs between reading a license (and the plan
	// or product it points at), or the plans a plan write checks, and
	// the transaction that writes it.
	// Tests use it to commit a change in that window; nil everywhere
	// else.
	beforeCutoffWrite func()
}

// feedNotGated refuses a maintenance change on a product
// whose update feeds are still public: the feed would hand a lapsed
// customer the newer releases, so the period would restrict only
// /license/download. Products that ship no releases have no feed to
// gate. The reverse — turning gating off while such plans exist — is
// refused in UpdateProduct.
func (h *AdminHandler) feedNotGated(c *gin.Context, prod *model.Product) bool {
	problem, err := h.feedGateCheck(c, h.Store.DB, prod)
	return h.writeFeedGateProblem(c, problem, err)
}

// feedGateProblem is a refusal a maintenance write earns from the
// product's feed gating state. It travels as an error so the check
// can run inside the transaction that holds the gating lock.
type feedGateProblem struct {
	code    string
	message string
	details gin.H
}

func (p *feedGateProblem) Error() string { return p.message }

// writeFeedGateProblem answers a refusal (409) or a failed check
// (500) and reports whether it wrote anything.
func (h *AdminHandler) writeFeedGateProblem(c *gin.Context, problem *feedGateProblem, err error) bool {
	if err != nil {
		response.Internal(c, err)
		return true
	}
	if problem == nil {
		return false
	}
	response.Conflict(c, problem.code, problem.message, problem.details)
	return true
}

// feedGateCheck reports why a plan or license with an update period
// may not be written for this product, or nil when it may.
func (h *AdminHandler) feedGateCheck(ctx context.Context, db bun.IDB, prod *model.Product) (*feedGateProblem, error) {
	if !model.ProductSupports(prod.Type, model.CapReleases) {
		return nil, nil
	}
	if !prod.FeedLicenseRequired {
		return &feedGateProblem{"FEED_NOT_GATED",
			"a plan with an update period or renewals needs the product's update feeds to require the license key (feed_license_required); the public feed would otherwise serve releases past the period",
			gin.H{"product_id": prod.ID}}, nil
	}
	return h.feedDrainCheck(ctx, db, prod)
}

// lockFeedGateIn takes the product's feed gating lock for this
// transaction and re-reads the gating state under it, answering why
// the write must be refused or nil. Checking outside the lock is not enough: an ungate and a
// re-gate committing in between restart the drain, and the trigger
// that guards the write sees only that the gate is on, so a period
// would be set while links from the public interval are still valid.
// Callers lock the row they are about to write first (see
// store.LockLicenseIn and friends): the triggers take this lock while
// the row they fire for is already locked, so reaching for it in the
// other order would deadlock against them.
func (h *AdminHandler) lockFeedGateIn(ctx context.Context, tx bun.Tx, productID string) (*feedGateProblem, error) {
	if err := store.FeedGatingLockIn(ctx, tx, productID); err != nil {
		return nil, err
	}
	prod, err := store.FindProductByIDIn(ctx, tx, productID)
	if err != nil {
		return nil, err
	}
	return h.feedGateCheck(ctx, tx, prod)
}

// planTypeError: what a plan configures is not available on its
// product's type as it is when the plan is written.
type planTypeError struct{ msg string }

func (e *planTypeError) Error() string { return e.msg }

// planShapeColumns are the plan fields whose validity depends on the
// product's type.
var planShapeColumns = []string{"max_activations", "max_seats", "license_model", "per_seat"}

// planFitsProductIn checks the plan against its product's type under
// the product's shape lock (see store.ProductShapeLockIn), the request
// having checked it against the type it read: a type change committed
// in between would otherwise leave, say, a desktop product with a plan
// selling seats. A plan sold per seat takes the max_seats the type
// gives it (see normalizePerSeat), and wrote reports whether that moved
// it. Called as the transaction's first statement.
func planFitsProductIn(ctx context.Context, tx bun.Tx, p *model.Plan) (wrote bool, err error) {
	if err := store.ProductShapeLockIn(ctx, tx, p.ProductID, false); err != nil {
		return false, err
	}
	t, err := store.ProductTypeIn(ctx, tx, p.ProductID)
	if err != nil {
		return false, err
	}
	if p.PerSeat {
		seats := 0
		if model.ProductSupports(t, model.CapSeats) {
			seats = 1
		}
		wrote = seats != p.MaxSeats
		p.MaxSeats = seats
	}
	switch {
	case !model.ProductSupports(t, model.CapActivations) && (p.MaxActivations > 0 || p.LicenseModel == "floating"):
		return false, &planTypeError{"the product is now a " + t + " product, which has no device activations; reload and set the plan again"}
	case !model.ProductSupports(t, model.CapSeats) && p.MaxSeats > 0:
		return false, &planTypeError{"the product is now a " + t + " product, which has no seats; reload and set the plan again"}
	}
	return wrote, nil
}

// planTypeRefused answers a planTypeError.
func planTypeRefused(c *gin.Context, err error) bool {
	var typeErr *planTypeError
	if !errors.As(err, &typeErr) {
		return false
	}
	response.Err(c, http.StatusBadRequest, "INCOMPATIBLE_PRODUCT_TYPE", typeErr.msg)
	return true
}

// createPlan and updatePlan write the plan, under the product's feed
// gating lock when the plan sells an update period or renewals: the
// gating state read before the write must still hold when it lands.
//
// Both check the plan against the product's type again under its shape
// lock (planFitsProductIn): createPlan always, updatePlan when the
// request touches a field that depends on it.
//
// A trial fallback the plan names is checked again under its lock (see
// store.LockTrialFallbackIn), so an edit of that plan cannot slip in
// between the check and the write.
func (h *AdminHandler) createPlan(c *gin.Context, p *model.Plan, needsGatedFeed bool) error {
	h.Store.FillPlanIDs(p)
	return h.Store.RunInTx(c, func(ctx context.Context, tx bun.Tx) error {
		if _, err := planFitsProductIn(ctx, tx, p); err != nil {
			return err
		}
		// Plans first, then the product, as everywhere.
		if p.TrialFallbackPlanID != "" {
			if err := store.LockTrialFallbackIn(ctx, tx, p.TrialFallbackPlanID, p.ProductID); err != nil {
				return err
			}
		}
		if !needsGatedFeed {
			return store.CreatePlanIn(ctx, tx, p)
		}
		if problem, err := h.maintenanceSwitchOff(ctx, tx); err != nil || problem != nil {
			return firstNonNil(err, problem)
		}
		// The row this insert references first, the gate after.
		if err := store.LockReferencedRowsIn(ctx, tx, "", p.ProductID); err != nil {
			return err
		}
		problem, err := h.lockFeedGateIn(ctx, tx, p.ProductID)
		if err != nil {
			return err
		}
		if problem != nil {
			return problem
		}
		return store.CreatePlanIn(ctx, tx, p)
	})
}

// invalidTermsError: the maintenance fields the request asks for do
// not hold together once merged with the plan under its lock.
type invalidTermsError struct{ msg string }

func (e *invalidTermsError) Error() string { return e.msg }

// planTermsRequest is what a plan update asked of the maintenance
// fields: nil means "not in this request", so the value under the
// plan's lock is kept rather than the snapshot this handler read.
type planTermsRequest struct {
	UpdatesDays          *int
	RenewalDays          *int
	StripeRenewalPriceID *string
	LicenseType          *string
}

// carried reports whether the request touched the maintenance fields
// at all — directly, or through a licence type that renormalises them.
func (t planTermsRequest) carried() bool {
	return t.UpdatesDays != nil || t.RenewalDays != nil || t.StripeRenewalPriceID != nil || t.LicenseType != nil
}

// mergeTermsIn rebuilds the maintenance fields from the plan as it
// reads under the lock plus what this request asked for. Two requests
// changing different fields would otherwise write each other's back:
// each holds a snapshot taken before the lock.
func mergeTermsIn(ctx context.Context, tx bun.Tx, p *model.Plan, terms planTermsRequest) (locked *model.Plan, changed bool, err error) {
	locked, err = store.FindPlanByIDIn(ctx, tx, p.ID)
	if err != nil {
		return nil, false, err
	}
	licenseType := locked.LicenseType
	if terms.LicenseType != nil {
		licenseType = *terms.LicenseType
	}
	in := maintenanceFields{
		UpdatesDays:          locked.UpdatesDays,
		RenewalDays:          locked.RenewalDays,
		StripeRenewalPriceID: locked.StripeRenewalPriceID,
	}
	if terms.UpdatesDays != nil {
		in.UpdatesDays = *terms.UpdatesDays
	}
	if terms.RenewalDays != nil {
		in.RenewalDays = *terms.RenewalDays
	}
	if terms.StripeRenewalPriceID != nil {
		in.StripeRenewalPriceID = *terms.StripeRenewalPriceID
	}
	merged, err := normalizeMaintenance(licenseType, in)
	if err != nil {
		// The merge is what the request really asks for, so this is a
		// validation failure like any other — answered 400, not 409.
		return locked, false, &invalidTermsError{err.Error()}
	}
	changed = merged.UpdatesDays != locked.UpdatesDays ||
		merged.RenewalDays != locked.RenewalDays ||
		merged.StripeRenewalPriceID != locked.StripeRenewalPriceID
	p.UpdatesDays, p.RenewalDays, p.StripeRenewalPriceID = merged.UpdatesDays, merged.RenewalDays, merged.StripeRenewalPriceID
	return locked, changed, nil
}

// fallback says what the write does to trial fallbacks: names a new one
// (checked again under that plan's lock), or may make this plan stop
// qualifying as one (refused, under this plan's lock, while trial plans
// name it).
func (h *AdminHandler) updatePlan(c *gin.Context, p *model.Plan, needsGatedFeed, typeChanged bool, terms planTermsRequest, cols []string, fallback planFallbackWrite) error {
	if len(cols) == 0 {
		return nil
	}
	shape := slices.ContainsFunc(cols, func(col string) bool { return slices.Contains(planShapeColumns, col) })
	if !needsGatedFeed && !typeChanged && !shape && !terms.carried() && fallback == (planFallbackWrite{}) {
		return h.Store.UpdatePlan(c, p, cols...)
	}
	return h.Store.RunInTx(c, func(ctx context.Context, tx bun.Tx) error {
		// The shape lock first, whatever this write touches: a change of
		// the product's type rewrites its per-seat plans' max_seats under
		// the product's row lock, and a write that took this plan's row
		// lock and then reached for the product's would cross it and
		// deadlock. Shared, it waits for the type change instead.
		if err := store.ProductShapeLockIn(ctx, tx, p.ProductID, false); err != nil {
			return err
		}
		if shape {
			wrote, err := planFitsProductIn(ctx, tx, p)
			if err != nil {
				return err
			}
			if wrote && !slices.Contains(cols, "max_seats") {
				cols = append(cols, "max_seats")
			}
		}
		// The row lock is what a license insert's foreign key waits
		// on, so a fulfilment either got its license in before this
		// (and the count below refuses the change) or blocks until
		// the new type is committed and builds from that. Rows in the
		// same order everywhere — plan, then product — and the gate
		// after both.
		// Two plans locked: this one, and the fallback it now names. In
		// ID order, so two trial plans naming each other wait instead of
		// deadlocking.
		lockFallback := func() error {
			if fallback.Names == "" {
				return nil
			}
			return store.LockTrialFallbackIn(ctx, tx, fallback.Names, p.ProductID)
		}
		if fallback.Names != "" && fallback.Names < p.ID {
			if err := lockFallback(); err != nil {
				return err
			}
		}
		if err := store.LockPlanIn(ctx, tx, p.ID); err != nil {
			return err
		}
		if fallback.Names > p.ID {
			if err := lockFallback(); err != nil {
				return err
			}
		}
		// Whether it qualifies as a fallback now, as it reads under the
		// lock, not as the request's snapshot did.
		var qualifiedBefore bool
		if fallback.Guard {
			before, err := store.FindPlanByIDIn(ctx, tx, p.ID)
			if err != nil {
				return err
			}
			qualifiedBefore = before.TrialFallbackRefusal(before.ProductID) == ""
		}
		if err := store.LockReferencedRowsIn(ctx, tx, "", p.ProductID); err != nil {
			return err
		}
		// The maintenance fields are decided here, on the plan as it
		// reads under the lock: what this request asked for over what
		// is there now, not over the snapshot it started from.
		var locked *model.Plan
		termsMoved := false
		if terms.carried() {
			var err error
			if locked, termsMoved, err = mergeTermsIn(ctx, tx, p, terms); err != nil {
				return err
			}
		}
		// Whether this is a type change is decided against the plan
		// under the lock, not the snapshot: a request that reads
		// "perpetual" and writes "perpetual" is a change if another
		// one turned it into a subscription in between — and the
		// licences that appeared under that type would be left with
		// the wrong shape.
		if terms.LicenseType != nil && locked != nil && *terms.LicenseType != locked.LicenseType {
			n, err := store.PlanLicenseCountIn(ctx, tx, p.ID)
			if err != nil {
				return err
			}
			if n > 0 {
				return store.ErrPlanHasLicenses
			}
		}
		// The switch is what stops new terms being sold, so it is
		// consulted when this write actually moves them — repeating
		// the values the plan already has is not a sale.
		sellsTerms := p.UpdatesDays > 0 || p.RenewalDays > 0 || p.StripeRenewalPriceID != ""
		if termsMoved && sellsTerms {
			if problem, err := h.maintenanceSwitchOff(ctx, tx); err != nil || problem != nil {
				return firstNonNil(err, problem)
			}
		}
		if p.UpdatesDays > 0 || p.StripeRenewalPriceID != "" {
			problem, err := h.lockFeedGateIn(ctx, tx, p.ProductID)
			if err != nil {
				return err
			}
			if problem != nil {
				return problem
			}
		}
		if slices.Contains(cols, "license_model") && p.LicenseModel == "floating" {
			if err := store.GuardKeylessTrialsIn(ctx, tx, p.ID); err != nil {
				return err
			}
		}
		if err := store.UpdatePlanIn(ctx, tx, p, cols...); err != nil {
			return err
		}
		// The row as written: one that stopped qualifying as a fallback
		// is rolled back if trial plans name it.
		if fallback.Guard && qualifiedBefore {
			after, err := store.FindPlanByIDIn(ctx, tx, p.ID)
			if err != nil {
				return err
			}
			if after.TrialFallbackRefusal(after.ProductID) != "" {
				return store.GuardTrialFallbackTargetIn(ctx, tx, p.ID)
			}
		}
		return nil
	})
}

// planFallbackWrite: Names is the fallback an update newly names; Guard
// is set when the update touches what makes a plan qualify as one (its
// price, type or maintenance terms), decided again under the lock.
type planFallbackWrite struct {
	Names string
	Guard bool
}

// changesWith adds a field to an audit entry when it has something to
// say, so the common case stays the same shape it always was.
func changesWith(changes map[string]any, key, value string) map[string]any {
	if value != "" {
		changes[key] = value
	}
	return changes
}

// errStripeBilledPlanChange: the licence is on a live Stripe
// subscription, and this endpoint does not move subscriptions.
var errStripeBilledPlanChange = errors.New("plan changes for a Stripe-billed licence belong in Stripe")

// firstNonNil returns err when it is set, otherwise the problem (as
// an error) — the shape every "check, then write" step inside a
// transaction returns.
func firstNonNil(err error, problem *feedGateProblem) error {
	if err != nil {
		return err
	}
	if problem != nil {
		return problem
	}
	return nil
}

// maintenanceSwitchOff reports the rollout confirmation as a refusal
// the caller can return from inside its transaction: the check before
// the write is cheap and gives the usual message, but the switch can
// go off between the two.
func (h *AdminHandler) maintenanceSwitchOff(ctx context.Context, tx bun.IDB) (*feedGateProblem, error) {
	on, err := store.MaintenanceFeaturesEnabledForWriteIn(ctx, tx)
	if err != nil || on {
		return nil, err
	}
	return &feedGateProblem{"MAINTENANCE_FEATURES_DISABLED",
		"maintenance-period features are switched off: finish rolling every replica to this version, then enable them in Settings (" + store.SettingMaintenanceFeatures + ")", nil}, nil
}

// feedGateRefused answers a refusal that came back from withFeedGate
// and reports whether it wrote the response.
func feedGateRefused(c *gin.Context, err error) bool {
	var problem *feedGateProblem
	if errors.As(err, &problem) {
		response.Conflict(c, problem.code, problem.message, problem.details)
		return true
	}
	return false
}

// feedDrainPending reports whether what the product's public feeds
// already handed out could still be used. The gate does not reach
// those: a shared cache may serve the feed for its max-age, and every
// copy of it carries presigned artifact URLs that stay valid for
// their own lifetime. Until the longer of the two has passed since
// the gate went up, a customer could fetch a release a cutoff
// excludes. A product that never published a release handed out
// nothing and needs no wait. Writes the response when it refuses.
func (h *AdminHandler) feedDrainPending(c *gin.Context, prod *model.Product) bool {
	problem, err := h.feedDrainCheck(c, h.Store.DB, prod)
	return h.writeFeedGateProblem(c, problem, err)
}

func (h *AdminHandler) feedDrainCheck(ctx context.Context, db bun.IDB, prod *model.Product) (*feedGateProblem, error) {
	// The link lifetime comes from the shared bound, so a replica
	// started with a shorter TTL than one of its peers cannot let the
	// wait end early; this replica's own configuration is only the
	// fallback.
	drain, left, err := store.FeedDrainLeftIn(ctx, db, prod, h.FeedURLTTL)
	if err != nil {
		return nil, err
	}
	if left <= 0 {
		return nil, nil
	}
	return &feedGateProblem{"FEED_CACHE_DRAINING",
		fmt.Sprintf("the update feeds were gated %s ago; download links handed out by the public feed stay valid for %s, so an update period can be set in %s (lower STORAGE_FEED_URL_TTL to reduce this)",
			time.Since(*prod.FeedGatedAt).Round(time.Second), drain, left.Round(time.Second)),
		gin.H{"product_id": prod.ID, "retry_after_seconds": int(left.Seconds()) + 1}}, nil
}

// maintenanceGated answers 409 while the switch is off. A settings
// read failure is an error, not an open gate.
func (h *AdminHandler) maintenanceGated(c *gin.Context) bool {
	on, err := h.Store.MaintenanceFeaturesEnabled(c)
	if err != nil {
		response.Internal(c, err)
		return true
	}
	if on {
		return false
	}
	response.Conflict(c, "MAINTENANCE_FEATURES_DISABLED",
		"maintenance-period features are switched off: finish rolling every replica to this version, then enable them in Settings ("+store.SettingMaintenanceFeatures+")", nil)
	return true
}

func NewAdminHandler(s *store.Store, wh *service.WebhookService, em *service.EmailService, ex *service.ExpiryChecker, ms *service.MeteredBillingSyncer) *AdminHandler {
	return &AdminHandler{Store: s, Webhook: wh, Email: em, Expiry: ex, Metered: ms}
}

// ─── Stats ───

func (h *AdminHandler) Stats(c *gin.Context) {
	stats, err := h.Store.GetStats(c)
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, stats)
}

// ─── Products ───

func (h *AdminHandler) ListProducts(c *gin.Context) {
	// type=desktop,hybrid narrows the catalogue to the kinds the
	// caller can use. An unknown kind is refused rather than ignored:
	// a typo that silently returned everything would have the
	// dashboard offer products its own page cannot accept.
	var types []string
	if v := strings.TrimSpace(c.Query("type")); v != "" {
		for t := range strings.SplitSeq(v, ",") {
			t = strings.TrimSpace(t)
			if !model.IsValidProductType(t) {
				response.BadRequest(c, "unknown product type: "+t)
				return
			}
			types = append(types, t)
		}
	}
	page := listPage(c)
	products, total, err := h.Store.ListProducts(c, c.Query("search"), types, page)
	if err != nil {
		response.Internal(c, err)
		return
	}
	ids := make([]string, len(products))
	for i := range products {
		ids[i] = products[i].ID
	}
	withHistory, err := h.Store.ProductsWithTrialClaims(c, ids)
	if err != nil {
		response.Internal(c, err)
		return
	}
	for i := range products {
		products[i].HasTrialHistory = withHistory[products[i].ID]
	}
	listOK(c, "products", products, total, page)
}

func (h *AdminHandler) GetProduct(c *gin.Context) {
	p, err := h.Store.FindProductByID(c, c.Param("id"))
	if err != nil {
		response.NotFound(c, "product not found")
		return
	}
	response.OK(c, p)
}

func (h *AdminHandler) CreateProduct(c *gin.Context) {
	var req struct {
		Name string `json:"name" binding:"required"`
		Slug string `json:"slug" binding:"required"`
		Type string `json:"type" binding:"required"`
		// LicensePrefix starts the product's keys; KG when left out.
		LicensePrefix string `json:"license_prefix"`
		// FeedLicenseRequired at creation is the easy moment to gate:
		// a product that has published nothing handed out no feed, so
		// the gate takes effect at once and no drain has to be waited
		// out. Doing it later works too, and then it does.
		FeedLicenseRequired bool `json:"feed_license_required"`
		// DownloadURL: optional page for {{.DownloadURL}} in emails.
		DownloadURL string `json:"download_url"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "name, slug, and type are required")
		return
	}
	req.DownloadURL = strings.TrimSpace(req.DownloadURL)
	if req.DownloadURL != "" {
		if err := apperr.ValidateHTTPURL("download_url", req.DownloadURL); err != nil {
			response.BadRequest(c, err.Message)
			return
		}
	}
	if req.Type != "desktop" && req.Type != "saas" && req.Type != "hybrid" {
		response.BadRequest(c, "type must be desktop, saas, or hybrid")
		return
	}
	if err := apperr.ValidateName("name", req.Name); err != nil {
		response.BadRequest(c, err.Message)
		return
	}
	if err := apperr.ValidateSlug(req.Slug); err != nil {
		response.BadRequest(c, err.Message)
		return
	}
	req.LicensePrefix = strings.ToUpper(strings.TrimSpace(req.LicensePrefix))
	if req.LicensePrefix == "" {
		req.LicensePrefix = "KG"
	}
	if err := apperr.ValidateLicensePrefix(req.LicensePrefix); err != nil {
		response.BadRequest(c, err.Message)
		return
	}

	// Same fence as switching the gate on later: while the maintenance
	// features are off, a replica that predates them may still be
	// serving, and it would answer the feed without a licence.
	if req.FeedLicenseRequired && h.maintenanceGated(c) {
		return
	}

	p := &model.Product{Name: req.Name, Slug: req.Slug, Type: req.Type, FeedLicenseRequired: req.FeedLicenseRequired,
		DownloadURL: req.DownloadURL, LicensePrefix: req.LicensePrefix}
	if err := h.Store.CreateProduct(c, p); err != nil {
		if store.IsUniqueViolation(err) {
			response.Err(c, http.StatusConflict, "DUPLICATE", "product slug already exists")
			return
		}
		response.Internal(c, err)
		return
	}

	h.Store.Audit(c, &model.AuditLog{
		Entity: "product", EntityID: p.ID, Action: "created",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"name": req.Name, "slug": req.Slug, "type": req.Type,
			"license_prefix": req.LicensePrefix, "feed_license_required": req.FeedLicenseRequired},
	})

	response.Created(c, p)
}

func (h *AdminHandler) UpdateProduct(c *gin.Context) {
	p, err := h.Store.FindProductByID(c, c.Param("id"))
	if err != nil {
		response.NotFound(c, "product not found")
		return
	}

	var req struct {
		Name                    string  `json:"name"`
		Slug                    string  `json:"slug"`
		Type                    string  `json:"type"`
		MinimumSupportedVersion *string `json:"minimum_supported_version"`
		MinimumSupportedMessage *string `json:"minimum_supported_message"`
		RequireSigning          *bool   `json:"require_signing"`
		FeedLicenseRequired     *bool   `json:"feed_license_required"`
		DownloadURL             *string `json:"download_url"`
		LicensePrefix           *string `json:"license_prefix"`
		DeviceTrialEnforcement  *bool   `json:"device_trial_enforcement"`
		KeylessTrials           *bool   `json:"keyless_trials"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request body")
		return
	}
	// Only the columns this request carries are written. A whole-row
	// write would put back everything the snapshot above holds, and a
	// concurrent change — an ungate and re-gate in particular, whose
	// timestamp decides how long the feeds must drain — would be
	// silently undone by an unrelated rename.
	cols := []string{}
	if req.Name != "" {
		if err := apperr.ValidateName("name", req.Name); err != nil {
			response.BadRequest(c, err.Message)
			return
		}
		p.Name = req.Name
		cols = append(cols, "name")
	}
	if req.Slug != "" {
		if err := apperr.ValidateSlug(req.Slug); err != nil {
			response.BadRequest(c, err.Message)
			return
		}
		p.Slug = req.Slug
		cols = append(cols, "slug")
	}
	// A new prefix applies to keys issued from now on. Keys are found by
	// their whole value, so the ones already issued keep working.
	if req.LicensePrefix != nil {
		v := strings.ToUpper(strings.TrimSpace(*req.LicensePrefix))
		if err := apperr.ValidateLicensePrefix(v); err != nil {
			response.BadRequest(c, err.Message)
			return
		}
		p.LicensePrefix = v
		cols = append(cols, "license_prefix")
	}
	prevType := p.Type
	if req.Type != "" {
		if req.Type != "desktop" && req.Type != "saas" && req.Type != "hybrid" {
			response.BadRequest(c, "type must be desktop, saas, or hybrid")
			return
		}
		// Only validate against existing plans when the type is
		// actually changing. Re-saving the same type is a no-op.
		if req.Type != p.Type {
			n, err := h.Store.CountPlansIncompatibleWithType(c, p.ID, req.Type)
			if err != nil {
				response.Internal(c, err)
				return
			}
			if n > 0 {
				response.Err(c, http.StatusConflict, "INCOMPATIBLE_PLANS",
					fmt.Sprintf("%d existing plan(s) use fields that are not valid for %s products; reset max_activations / max_seats / license_model on those plans first",
						n, req.Type))
				return
			}
		}
		if !model.ProductSupports(req.Type, model.CapReleases) && req.Type != p.Type {
			// Published releases cannot be deleted, so "no releases at
			// all" would make the change impossible for any product
			// that ever shipped. Yanked releases are withdrawn already;
			// only live (published) and draft ones block.
			total, err := h.Store.CountReleases(c, store.ReleaseFilter{ProductID: p.ID})
			if err != nil {
				response.Internal(c, err)
				return
			}
			yanked, err := h.Store.CountReleases(c, store.ReleaseFilter{ProductID: p.ID, Status: model.ReleaseStatusYanked})
			if err != nil {
				response.Internal(c, err)
				return
			}
			if n := total - yanked; n > 0 {
				response.Err(c, http.StatusBadRequest, "INCOMPATIBLE_PRODUCT_TYPE",
					fmt.Sprintf("cannot change type to %s: %d release(s) would become unreachable — delete draft releases and yank published ones first", req.Type, n))
				return
			}
		}
		p.Type = req.Type
		cols = append(cols, "type")
	}
	if req.DeviceTrialEnforcement != nil {
		p.DeviceTrialEnforcement = *req.DeviceTrialEnforcement
		cols = append(cols, "device_trial_enforcement")
	}
	if req.KeylessTrials != nil {
		p.KeylessTrials = *req.KeylessTrials
		cols = append(cols, "keyless_trials")
	}
	if p.KeylessTrials && !p.DeviceTrialEnforcement {
		response.BadRequest(c, "keyless trials require device trial enforcement")
		return
	}
	if p.DeviceTrialEnforcement && !model.ProductSupports(p.Type, model.CapActivations) {
		response.BadRequest(c, "device trials require a product that supports activation")
		return
	}
	if req.MinimumSupportedVersion != nil {
		v := strings.TrimSpace(*req.MinimumSupportedVersion)
		if v != "" {
			if err := apperr.ValidateSemver(v); err != nil {
				response.BadRequest(c, err.Message)
				return
			}
		}
		p.MinimumSupportedVersion = v
		cols = append(cols, "minimum_supported_version")
	}
	if req.MinimumSupportedMessage != nil {
		msg := strings.TrimSpace(*req.MinimumSupportedMessage)
		if len(msg) > 1024 {
			response.BadRequest(c, "minimum_supported_message must be ≤ 1024 chars")
			return
		}
		p.MinimumSupportedMessage = msg
		cols = append(cols, "minimum_supported_message")
	}
	// The message explains the floor and means nothing without one. A
	// message sent where no floor will be set is refused rather than
	// dropped, so the caller learns it did not take.
	if req.MinimumSupportedMessage != nil && strings.TrimSpace(*req.MinimumSupportedMessage) != "" && p.MinimumSupportedVersion == "" {
		response.BadRequest(c, "minimum_supported_message needs a minimum_supported_version: set the version in the same request, or keep the one already set")
		return
	}
	// Turning the floor off clears its message, so a later floor never
	// shows a message written for an earlier one.
	if p.MinimumSupportedVersion == "" && p.MinimumSupportedMessage != "" {
		p.MinimumSupportedMessage = ""
		if !slices.Contains(cols, "minimum_supported_message") {
			cols = append(cols, "minimum_supported_message")
		}
	}
	if req.RequireSigning != nil {
		p.RequireSigning = *req.RequireSigning
		cols = append(cols, "require_signing")
	}
	if req.DownloadURL != nil {
		v := strings.TrimSpace(*req.DownloadURL)
		if v != "" {
			if err := apperr.ValidateHTTPURL("download_url", v); err != nil {
				response.BadRequest(c, err.Message)
				return
			}
		}
		p.DownloadURL = v
		cols = append(cols, "download_url")
	}
	wasGated, wasReleases := p.FeedLicenseRequired, model.ProductSupports(prevType, model.CapReleases)
	// gatingNow marks a request that switches the gate on. The instant
	// it went up is written by the database when the row is written,
	// not read from this replica's clock before the transaction: the
	// public feed keeps serving until the write commits, and replicas
	// need not agree on the time.
	gatingNow := false
	if req.FeedLicenseRequired != nil {
		if *req.FeedLicenseRequired && !p.FeedLicenseRequired {
			if h.maintenanceGated(c) {
				return
			}
			gatingNow = true
			now := time.Now()
			p.FeedGatedAt = &now
		}
		p.FeedLicenseRequired = *req.FeedLicenseRequired
		cols = append(cols, "feed_license_required")
	}
	// The product must not end up release-capable with public feeds
	// while anything the feed gate protects exists — whether the gate
	// was switched off, or a saas product (no feed, so no gate needed)
	// became a desktop or hybrid one. The database trigger holds the
	// same rule for concurrent writes.
	if model.ProductSupports(p.Type, model.CapReleases) && !p.FeedLicenseRequired && (wasGated || !wasReleases) {
		has, err := h.Store.ProductHasMaintenance(c, p.ID)
		if err != nil {
			response.Internal(c, err)
			return
		}
		if has && !wasReleases {
			response.Conflict(c, "FEED_NOT_GATED",
				"this product has plans or licenses with an update period; enable feed_license_required in the same change so its new update feeds require the license key", nil)
			return
		}
		if has {
			response.Conflict(c, "BOUNDED_PLANS_EXIST",
				"update feeds must keep requiring the license key while a plan of this product sells an update period or renewals, or a license still has an update cutoff", nil)
			return
		}
	}
	// Giving a product its feeds back is the same exposure as gating
	// them: links handed out while it last served public feeds keep
	// working. A saas product serves no feed, so periods may be set
	// on it freely; turning it back into a desktop or hybrid one must
	// therefore wait out those links, not just switch the gate on.
	// Whether anything the feed gate protects exists is decided under
	// the product's row lock inside the write: a bounded plan or a
	// cutoff may be created on a saas product at any moment — it
	// serves no feed — and one created after a check out here would
	// otherwise get its feeds back without the wait.
	restoringFeeds := !wasReleases && model.ProductSupports(p.Type, model.CapReleases) && p.FeedLicenseRequired
	if h.beforeCutoffWrite != nil {
		h.beforeCutoffWrite()
	}

	// The write happens under the gating lock with the drain checked
	// there: the gate could be switched off and on again between a
	// check and the write, which restarts it.
	//
	// Set when the gate was saved but the type change has to wait for
	// the drain: that half of the request commits, so it travels
	// beside the transaction rather than as its error.
	var waiting *feedGateProblem
	typeChange := slices.Contains(cols, "type")
	err = h.Store.RunInTx(c, func(ctx context.Context, tx bun.Tx) error {
		// A change of type waits for the writes that depend on the type
		// (plans, releases) and they for it, so what is counted below is
		// what the product holds when it changes (see
		// store.ProductShapeLockIn). First, before any row lock.
		if typeChange {
			if err := store.ProductShapeLockIn(ctx, tx, p.ID, true); err != nil {
				return err
			}
		}
		// Row first, then the gate: the order the triggers use.
		fresh, err := store.LockProductIn(ctx, tx, p.ID)
		if err != nil {
			return err
		}
		if err := store.FeedGatingLockIn(ctx, tx, p.ID); err != nil {
			return err
		}
		if typeChange && fresh.Type != p.Type {
			problem, err := productTypeChangeProblemIn(ctx, tx, p.ID, p.Type)
			if err != nil {
				return err
			}
			if problem != nil {
				return problem
			}
		}
		rest := cols
		if gatingNow {
			// The gate goes up in its own statement so the instant it
			// went up is the database's, and so it survives even when
			// the rest of the request is refused below.
			if err := store.UpdateProductGatingNowIn(ctx, tx, p, "feed_license_required"); err != nil {
				return err
			}
			rest = slices.DeleteFunc(slices.Clone(cols), func(c string) bool { return c == "feed_license_required" })
		} else {
			// Never write back the instant this request read: another
			// one may have re-gated since, and the wait runs from that.
			p.FeedGatedAt = fresh.FeedGatedAt
		}
		if restoringFeeds {
			has, err := store.ProductHasMaintenanceIn(ctx, tx, p.ID)
			if err != nil {
				return err
			}
			if !has {
				return store.UpdateProductIn(ctx, tx, p, rest...)
			}
			problem, err := h.feedDrainCheck(ctx, tx, p)
			if err != nil {
				return err
			}
			if problem != nil {
				// The type change waits. Only the gate was written —
				// the rest of the request is refused with it, so a
				// caller reading the 409 as "nothing happened" is
				// wrong about one thing only, and the message says
				// which. Leaving the gate in memory alone would
				// restart the wait on every retry and the product
				// could never get its feeds back.
				problem.message = "the update feeds now require the license key and only that was saved; the type change and any other field in this request were not applied: " + problem.message
				waiting = problem
				return nil
			}
		}
		if len(rest) == 0 {
			return nil
		}
		return store.UpdateProductIn(ctx, tx, p, rest...)
	})
	if err != nil {
		var typeProblem *apperr.AppError
		if errors.As(err, &typeProblem) {
			writeAppErr(c, typeProblem)
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			// Deleted after this handler read it.
			response.NotFound(c, "product not found")
			return
		}
		if feedGateRefused(c, err) {
			return
		}
		if feedGateConflict(c, err) {
			return
		}
		if store.IsUniqueViolation(err) {
			response.Err(c, http.StatusConflict, "DUPLICATE", "product slug already exists")
			return
		}
		// A concurrent edit changed the other half of the trials setting
		// after this request checked it.
		if strings.Contains(err.Error(), "products_keyless_trials_need_limit") ||
			strings.Contains(err.Error(), "products_device_trials_need_activation") {
			response.Err(c, http.StatusConflict, "CONFLICT", "the product's trial settings changed meanwhile; reload and try again")
			return
		}
		response.Internal(c, err)
		return
	}
	if waiting != nil {
		response.Conflict(c, waiting.code, waiting.message, waiting.details)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "product", EntityID: p.ID, Action: "updated",
		ActorType: "admin", ActorID: adminID(c),
	})
	response.OK(c, p)
}

// productTypeChangeProblemIn is the check UpdateProduct makes before its
// transaction, made again under the product's shape lock: plans that
// use what the new type lacks, or releases it would leave unreachable,
// refuse the change. Nil when it may go ahead.
func productTypeChangeProblemIn(ctx context.Context, tx bun.Tx, productID, newType string) (*apperr.AppError, error) {
	n, err := store.CountPlansIncompatibleWithTypeIn(ctx, tx, productID, newType)
	if err != nil {
		return nil, err
	}
	if n > 0 {
		return apperr.New(409, "INCOMPATIBLE_PLANS",
			fmt.Sprintf("%d existing plan(s) use fields that are not valid for %s products; reset max_activations / max_seats / license_model on those plans first", n, newType)), nil
	}
	if !model.ProductSupports(newType, model.CapReleases) {
		live, err := store.CountLiveReleasesIn(ctx, tx, productID)
		if err != nil {
			return nil, err
		}
		if live > 0 {
			return apperr.New(400, "INCOMPATIBLE_PRODUCT_TYPE",
				fmt.Sprintf("cannot change type to %s: %d release(s) would become unreachable — delete draft releases and yank published ones first", newType, live)), nil
		}
	}
	return nil, nil
}

func (h *AdminHandler) DeleteProduct(c *gin.Context) {
	id := c.Param("id")
	// Plans, licences and releases each hold the product by a
	// foreign key the database refuses to break. Counting them here
	// is what turns "an internal error occurred" — with the reason
	// only in Postgres's log — into a sentence saying what to clear
	// first. Licences are named first: only a revoked or expired one
	// with no payment on record can be deleted (DeleteLicense); the rest
	// are revoked and stay.
	plans, licenses, releases, err := h.Store.ProductBlockers(c, id)
	if err != nil {
		response.Internal(c, err)
		return
	}
	switch {
	case licenses > 0:
		response.Err(c, http.StatusConflict, "HAS_LICENSES", "cannot delete product with existing licenses")
		return
	case releases > 0:
		response.Err(c, http.StatusConflict, "HAS_RELEASES",
			"cannot delete a product that still has releases; delete them first")
		return
	case plans > 0:
		response.Err(c, http.StatusConflict, "HAS_PLANS",
			"cannot delete a product that still has plans; delete them first")
		return
	}
	if err := h.Store.DeleteProduct(c, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			response.NotFound(c, "product not found")
			return
		}
		if store.IsStillReferenced(err) {
			// A plan, licence or release was added after the count above.
			response.Err(c, http.StatusConflict, "PRODUCT_IN_USE",
				"something was added to this product while it was being deleted; reload to see what, and delete it first")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "product", EntityID: id, Action: "deleted",
		ActorType: "admin", ActorID: adminID(c),
	})
	response.NoContent(c)
}

// ─── Plans ───

func (h *AdminHandler) ListPlans(c *gin.Context) {
	page := listPage(c)
	plans, total, err := h.Store.ListPlans(c, c.Query("product_id"), c.Query("search"), page)
	if err != nil {
		response.Internal(c, err)
		return
	}
	listOK(c, "plans", plans, total, page)
}

func (h *AdminHandler) GetPlan(c *gin.Context) {
	p, err := h.Store.FindPlanByID(c, c.Param("id"))
	if err != nil {
		response.NotFound(c, "plan not found")
		return
	}
	response.OK(c, p)
}

// PlanSeatImpact answers how many of the plan's licenses have more people
// joined than a new max_seats allows, so the dashboard can say so before
// an admin lowers it. A change applies to every license on the plan at
// once; on those over the limit the members who joined last are paused.
//
// GET /admin/plans/:id/seat-impact?max_seats=N → {max_seats, licenses_over}
func (h *AdminHandler) PlanSeatImpact(c *gin.Context) {
	maxSeats, err := strconv.Atoi(c.Query("max_seats"))
	if err != nil || maxSeats < 0 {
		response.BadRequest(c, "max_seats must be a whole number, 0 or more")
		return
	}
	p, err := h.Store.FindPlanByID(c, c.Param("id"))
	if err != nil {
		response.NotFound(c, "plan not found")
		return
	}
	n, err := h.Store.CountLicensesOverSeatLimit(c, p.ID, maxSeats)
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, gin.H{"max_seats": maxSeats, "licenses_over": n})
}

// normalizeBillingInterval validates a plan's billing interval against
// its license type. The interval is descriptive (checkout mode comes
// from the Stripe price), so a perpetual plan carries none: it is paid
// once and never renews, and showing "monthly" on it would promise a
// renewal that never happens.
func normalizeBillingInterval(licenseType, interval string) (string, error) {
	switch interval {
	case "", "month", "year":
	default:
		return "", errors.New("billing_interval must be month, year, or empty")
	}
	if licenseType == "perpetual" {
		return "", nil
	}
	return interval, nil
}

// maintenanceFields are the plan fields that describe a perpetual
// license's update period and how more of it is sold.
type maintenanceFields struct {
	UpdatesDays          int
	RenewalDays          int
	StripeRenewalPriceID string
}

// validateStripePriceID refuses anything that is not a Stripe price
// id. A product id or a payment-link id is accepted by nothing
// downstream: Stripe rejects the checkout, and the customer is the
// one who meets the failure, on the plan's buy button.
func validateStripePriceID(field, id string) error {
	id = strings.TrimSpace(id)
	if id == "" || strings.HasPrefix(id, "price_") {
		return nil
	}
	return errors.New(field + " must be a Stripe price id (price_...)")
}

// normalizeMaintenance validates the maintenance fields against the
// license type. Only perpetual licenses have a separate update
// period; on every other type the fields are cleared, mirroring the
// billing interval. A renewal price without a renewal length would
// sell nothing, so the pair is required together.
func normalizeMaintenance(licenseType string, m maintenanceFields) (maintenanceFields, error) {
	if licenseType != "perpetual" {
		return maintenanceFields{}, nil
	}
	m.StripeRenewalPriceID = strings.TrimSpace(m.StripeRenewalPriceID)
	switch {
	case m.UpdatesDays < 0:
		return m, errors.New("updates_days cannot be negative")
	case m.UpdatesDays > 3650:
		return m, errors.New("updates_days cannot exceed 3650")
	case m.RenewalDays < 0:
		return m, errors.New("renewal_days cannot be negative")
	case m.RenewalDays > 3650:
		return m, errors.New("renewal_days cannot exceed 3650")
	case m.StripeRenewalPriceID != "" && m.RenewalDays == 0:
		return m, errors.New("renewal_days is required when stripe_renewal_price_id is set")
	case m.StripeRenewalPriceID != "" && !strings.HasPrefix(m.StripeRenewalPriceID, "price_"):
		return m, errors.New("stripe_renewal_price_id must be a Stripe price id (price_...)")
	}
	return m, nil
}

func (h *AdminHandler) CreatePlan(c *gin.Context) {
	var req struct {
		ProductID       string `json:"product_id" binding:"required"`
		Name            string `json:"name" binding:"required"`
		Slug            string `json:"slug" binding:"required"`
		LicenseType     string `json:"license_type" binding:"required"`
		BillingInterval string `json:"billing_interval"`
		// Pointer so "omitted" (default to 3 where the product
		// supports activations) and an explicit 0 (no devices, as
		// UpdatePlan already accepts) stay distinguishable.
		MaxActivations *int `json:"max_activations"`
		MaxSeats       int  `json:"max_seats"`
		TrialDays      int  `json:"trial_days"`
		// Pointers so "omitted" (use the default) and an explicit 0
		// ("no grace", "no timeout") stay distinguishable. Before, a
		// zero-grace plan could only be made with a second PUT.
		GraceDays            *int   `json:"grace_days"`
		StripePriceID        string `json:"stripe_price_id"`
		UpdatesDays          int    `json:"updates_days"`
		RenewalDays          int    `json:"renewal_days"`
		StripeRenewalPriceID string `json:"stripe_renewal_price_id"`
		LicenseModel         string `json:"license_model"`
		FloatingTimeout      *int   `json:"floating_timeout"`
		TokenTTLDays         int    `json:"token_ttl_days"`
		SelfSignup           bool   `json:"self_signup"`
		SignupDailyCap       int    `json:"signup_daily_cap"`
		SignupConsentText    string `json:"signup_consent_text"`
		TrialFallbackPlanID  string `json:"trial_fallback_plan_id"`
		SortOrder            int    `json:"sort_order"`
		// PerSeat sells the plan by the seat, between MinQuantity and
		// MaxQuantity (1 and 100 when left out).
		PerSeat     bool `json:"per_seat"`
		MinQuantity int  `json:"min_quantity"`
		MaxQuantity int  `json:"max_quantity"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "product_id, name, slug, and license_type are required")
		return
	}

	if err := apperr.ValidateName("name", req.Name); err != nil {
		response.BadRequest(c, err.Message)
		return
	}
	if err := apperr.ValidateSlug(req.Slug); err != nil {
		response.BadRequest(c, err.Message)
		return
	}

	switch req.LicenseType {
	case "subscription", "perpetual", "trial":
	default:
		response.BadRequest(c, "license_type must be subscription, perpetual, or trial")
		return
	}
	billingInterval, err := normalizeBillingInterval(req.LicenseType, req.BillingInterval)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	maint, err := normalizeMaintenance(req.LicenseType, maintenanceFields{
		UpdatesDays: req.UpdatesDays, RenewalDays: req.RenewalDays, StripeRenewalPriceID: req.StripeRenewalPriceID,
	})
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	graceDays := 7
	if req.GraceDays != nil {
		graceDays = *req.GraceDays
	}
	// grace_days keeps an explicit 0 (no grace); floating_timeout does
	// not, because a zero session timeout is meaningless and the
	// runtime substitutes 30 anyway — storing 0 would just make the
	// plan page disagree with behaviour.
	floatingTimeout := 30
	if req.FloatingTimeout != nil {
		if *req.FloatingTimeout < 0 {
			response.BadRequest(c, "floating_timeout cannot be negative")
			return
		}
		if *req.FloatingTimeout > 0 {
			floatingTimeout = *req.FloatingTimeout
		}
	}
	maxActivations := 0
	if req.MaxActivations != nil {
		maxActivations = *req.MaxActivations
	}
	if err := validatePlanNumericBounds(planBounds{
		MaxActivations:  maxActivations,
		MaxSeats:        req.MaxSeats,
		TrialDays:       req.TrialDays,
		GraceDays:       graceDays,
		FloatingTimeout: floatingTimeout,
		TokenTTLDays:    req.TokenTTLDays,
	}); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	licenseModel := req.LicenseModel
	if licenseModel == "" {
		licenseModel = "standard"
	}
	if licenseModel != "standard" && licenseModel != "floating" {
		response.BadRequest(c, "license_model must be standard or floating")
		return
	}
	// Product-type capability gating. The product decides WHAT a plan
	// can configure; price model (perpetual/subscription/trial) stays
	// orthogonal. Example: a saas product's plan must not set
	// max_activations (no per-device licensing). A desktop product's
	// plan must not set max_seats. Hybrid allows both.
	prod, err := h.Store.FindProductByID(c, req.ProductID)
	if err != nil {
		response.NotFound(c, "product not found")
		return
	}
	if maxActivations > 0 && !model.ProductSupports(prod.Type, model.CapActivations) {
		response.Err(c, http.StatusBadRequest, "INCOMPATIBLE_PRODUCT_TYPE",
			"max_activations is not supported for "+prod.Type+" products (use a hybrid or desktop product)")
		return
	}
	if req.MaxSeats > 0 && !model.ProductSupports(prod.Type, model.CapSeats) {
		response.Err(c, http.StatusBadRequest, "INCOMPATIBLE_PRODUCT_TYPE",
			"max_seats is not supported for "+prod.Type+" products (use a hybrid or saas product)")
		return
	}
	// Default MaxActivations only when the field was omitted and the
	// product supports activations. An explicit 0 is kept (no devices),
	// matching UpdatePlan; products without activations stay at 0 (the
	// runtime guards prevent activation-family endpoints from being
	// called).
	if req.MaxActivations == nil && model.ProductSupports(prod.Type, model.CapActivations) {
		maxActivations = 3
	}
	if licenseModel == "floating" && !model.ProductSupports(prod.Type, model.CapActivations) {
		response.Err(c, http.StatusBadRequest, "INCOMPATIBLE_PRODUCT_TYPE",
			"floating license_model is not supported for "+prod.Type+" products")
		return
	}
	if req.MinQuantity == 0 {
		req.MinQuantity = 1
	}
	if req.MaxQuantity == 0 {
		req.MaxQuantity = max(100, req.MinQuantity)
	}
	seat := perSeatFields{PerSeat: req.PerSeat, MinQuantity: req.MinQuantity, MaxQuantity: req.MaxQuantity}
	if req.MaxSeats, err = normalizePerSeat(req.LicenseType, prod.Type, seat, req.MaxSeats); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	if !req.PerSeat {
		// Nothing reads them; the defaults keep the row valid.
		req.MinQuantity, req.MaxQuantity = 1, 100
	}

	req.StripePriceID = strings.TrimSpace(req.StripePriceID)
	if err := validateStripePriceID("stripe_price_id", req.StripePriceID); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	if h.stripePricesTaken(c, req.StripePriceID, maint.StripeRenewalPriceID, "") {
		return
	}
	req.SignupConsentText = strings.TrimSpace(req.SignupConsentText)
	if err := validateSelfSignup(req.SelfSignup, req.SignupDailyCap, req.SignupConsentText,
		req.StripePriceID, maint); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	req.TrialFallbackPlanID = strings.TrimSpace(req.TrialFallbackPlanID)
	if problem, err := h.trialFallbackProblem(c, "", req.ProductID, req.LicenseType, req.TrialFallbackPlanID); err != nil {
		response.Internal(c, err)
		return
	} else if problem != "" {
		response.BadRequest(c, problem)
		return
	}
	needsGatedFeed := maint.UpdatesDays > 0 || maint.StripeRenewalPriceID != ""
	if needsGatedFeed && h.maintenanceGated(c) {
		return
	}
	if needsGatedFeed && h.feedNotGated(c, prod) {
		return
	}

	p := &model.Plan{
		ProductID:            req.ProductID,
		Name:                 req.Name,
		Slug:                 req.Slug,
		LicenseType:          req.LicenseType,
		BillingInterval:      billingInterval,
		MaxActivations:       maxActivations,
		MaxSeats:             req.MaxSeats,
		TrialDays:            req.TrialDays,
		GraceDays:            graceDays,
		StripePriceID:        req.StripePriceID,
		UpdatesDays:          maint.UpdatesDays,
		RenewalDays:          maint.RenewalDays,
		StripeRenewalPriceID: maint.StripeRenewalPriceID,
		LicenseModel:         licenseModel,
		FloatingTimeout:      floatingTimeout,
		TokenTTLDays:         req.TokenTTLDays,
		SelfSignup:           req.SelfSignup,
		SignupDailyCap:       req.SignupDailyCap,
		SignupConsentText:    req.SignupConsentText,
		TrialFallbackPlanID:  req.TrialFallbackPlanID,
		PerSeat:              req.PerSeat,
		MinQuantity:          req.MinQuantity,
		MaxQuantity:          req.MaxQuantity,
		Active:               true,
		SortOrder:            req.SortOrder,
	}
	if h.beforeCutoffWrite != nil {
		h.beforeCutoffWrite()
	}
	if err := h.createPlan(c, p, needsGatedFeed); err != nil {
		if trialFallbackRefused(c, err) || planTypeRefused(c, err) {
			return
		}
		if feedGateRefused(c, err) {
			return
		}
		if isStripePriceConflict(err) {
			response.Err(c, http.StatusConflict, "STRIPE_PRICE_IN_USE", "stripe_price_id is already used by another plan")
			return
		}
		if store.IsSelfSignupPlanConflict(err) {
			response.BadRequest(c, "self_signup is only available on plans without a stripe_price_id, update period or renewals")
			return
		}
		if store.IsTrialFallbackPlanConflict(err) {
			response.BadRequest(c, "trial_fallback_plan_id is only available on trial plans, and cannot be the plan itself")
			return
		}
		if store.IsTrialFallbackMissing(err) {
			// Deleted after it was checked.
			response.BadRequest(c, "trial_fallback_plan_id: plan not found")
			return
		}
		if feedGateConflict(c, err) {
			return
		}
		if store.IsUniqueViolation(err) {
			response.Err(c, http.StatusConflict, "DUPLICATE", "plan slug already exists for this product")
			return
		}
		if errors.Is(err, sql.ErrNoRows) || store.IsForeignKeyViolation(err) {
			// The product was deleted after it was checked.
			response.NotFound(c, "product not found")
			return
		}
		response.Internal(c, err)
		return
	}

	h.Store.Audit(c, &model.AuditLog{
		Entity: "plan", EntityID: p.ID, Action: "created",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"name": req.Name, "product_id": req.ProductID},
	})

	response.Created(c, p)
}

func (h *AdminHandler) UpdatePlan(c *gin.Context) {
	p, err := h.Store.FindPlanByID(c, c.Param("id"))
	if err != nil {
		response.NotFound(c, "plan not found")
		return
	}
	stored := *p

	var req struct {
		Name                 *string `json:"name"`
		Slug                 *string `json:"slug"`
		LicenseType          *string `json:"license_type"`
		BillingInterval      *string `json:"billing_interval"`
		MaxActivations       *int    `json:"max_activations"`
		MaxSeats             *int    `json:"max_seats"`
		TrialDays            *int    `json:"trial_days"`
		GraceDays            *int    `json:"grace_days"`
		StripePriceID        *string `json:"stripe_price_id"`
		UpdatesDays          *int    `json:"updates_days"`
		RenewalDays          *int    `json:"renewal_days"`
		StripeRenewalPriceID *string `json:"stripe_renewal_price_id"`
		LicenseModel         *string `json:"license_model"`
		FloatingTimeout      *int    `json:"floating_timeout"`
		TokenTTLDays         *int    `json:"token_ttl_days"`
		SelfSignup           *bool   `json:"self_signup"`
		SignupDailyCap       *int    `json:"signup_daily_cap"`
		SignupConsentText    *string `json:"signup_consent_text"`
		TrialFallbackPlanID  *string `json:"trial_fallback_plan_id"`
		Active               *bool   `json:"active"`
		SortOrder            *int    `json:"sort_order"`
		PerSeat              *bool   `json:"per_seat"`
		MinQuantity          *int    `json:"min_quantity"`
		MaxQuantity          *int    `json:"max_quantity"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request body")
		return
	}

	// Capability gating mirrors CreatePlan: validate against the parent
	// product's type. Look up the product once.
	prod, err := h.Store.FindProductByID(c, p.ProductID)
	if err != nil {
		response.Internal(c, err)
		return
	}
	if req.MaxActivations != nil && *req.MaxActivations > 0 && !model.ProductSupports(prod.Type, model.CapActivations) {
		response.Err(c, http.StatusBadRequest, "INCOMPATIBLE_PRODUCT_TYPE",
			"max_activations is not supported for "+prod.Type+" products")
		return
	}
	if req.MaxSeats != nil && *req.MaxSeats > 0 && !model.ProductSupports(prod.Type, model.CapSeats) {
		response.Err(c, http.StatusBadRequest, "INCOMPATIBLE_PRODUCT_TYPE",
			"max_seats is not supported for "+prod.Type+" products")
		return
	}
	if req.LicenseModel != nil {
		if *req.LicenseModel != "standard" && *req.LicenseModel != "floating" {
			response.BadRequest(c, "license_model must be standard or floating")
			return
		}
		if *req.LicenseModel == "floating" && !model.ProductSupports(prod.Type, model.CapActivations) {
			response.Err(c, http.StatusBadRequest, "INCOMPATIBLE_PRODUCT_TYPE",
				"floating license_model is not supported for "+prod.Type+" products")
			return
		}
	}
	// Mirror CreatePlan's license_type enum guard. Without this, an
	// UPDATE could persist arbitrary strings (e.g. "free", "pro") that
	// downstream branching (trial-only logic, billing routing) would
	// silently treat as the default branch.
	typeChanged := false
	if req.LicenseType != nil {
		switch *req.LicenseType {
		case "subscription", "perpetual", "trial":
		default:
			response.BadRequest(c, "license_type must be subscription, perpetual, or trial")
			return
		}
		// Licenses take their period, billing and update rules from
		// the plan's type; changing it under them would leave every
		// existing license with the wrong state (a subscription
		// license has no update period, a perpetual one no Stripe
		// subscription). Move the licenses to another plan first.
		// The count is only worth trusting when it cannot change
		// before the write: a fulfilment holding a stale copy of the
		// plan would otherwise create the first license — with the
		// subscription row the old type implies — just after the
		// count came back zero. Re-checked under the plan's row lock
		// in the write transaction below; this one keeps the common
		// refusal cheap and its message unchanged.
		typeChanged = *req.LicenseType != p.LicenseType
		if typeChanged {
			if n, err := h.Store.PlanLicenseCount(c, p.ID); err != nil {
				response.Internal(c, err)
				return
			} else if n > 0 {
				response.Err(c, http.StatusConflict, "HAS_LICENSES",
					"cannot change the license type of a plan that has licenses; move them to another plan first")
				return
			}
		}
	}
	// The interval is checked against the license type the row will
	// have after this update, so switching a plan to perpetual clears
	// a stale interval even when the request doesn't mention it.
	licenseType := p.LicenseType
	if req.LicenseType != nil {
		licenseType = *req.LicenseType
	}
	// Whether a plan sells per seat is set when it is created. Switched
	// later, the licences on it, and checkouts already open for its
	// price, would be paid one way and limited the other: a new plan
	// sells the other way.
	if req.PerSeat != nil && *req.PerSeat != p.PerSeat {
		response.Err(c, http.StatusConflict, "PER_SEAT_LOCKED",
			"whether a plan is sold per seat is set when it is created; create a new plan to sell the other way")
		return
	}
	seat := perSeatFields{PerSeat: p.PerSeat, MinQuantity: p.MinQuantity, MaxQuantity: p.MaxQuantity}
	if req.MinQuantity != nil {
		seat.MinQuantity = *req.MinQuantity
	}
	if req.MaxQuantity != nil {
		seat.MaxQuantity = *req.MaxQuantity
	}
	maxSeats := p.MaxSeats
	if req.MaxSeats != nil {
		maxSeats = *req.MaxSeats
	}
	if maxSeats, err = normalizePerSeat(licenseType, prod.Type, seat, maxSeats); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	// A plan sold per seat keeps the max_seats normalizePerSeat gives
	// it, whatever the request sent.
	if seat.PerSeat && (req.MaxSeats != nil || maxSeats != p.MaxSeats) {
		req.MaxSeats = &maxSeats
	}
	billingInterval := p.BillingInterval
	if req.BillingInterval != nil {
		billingInterval = *req.BillingInterval
	}
	billingInterval, err = normalizeBillingInterval(licenseType, billingInterval)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	maintIn := maintenanceFields{UpdatesDays: p.UpdatesDays, RenewalDays: p.RenewalDays, StripeRenewalPriceID: p.StripeRenewalPriceID}
	if req.UpdatesDays != nil {
		maintIn.UpdatesDays = *req.UpdatesDays
	}
	if req.RenewalDays != nil {
		maintIn.RenewalDays = *req.RenewalDays
	}
	if req.StripeRenewalPriceID != nil {
		maintIn.StripeRenewalPriceID = *req.StripeRenewalPriceID
	}
	maint, err := normalizeMaintenance(licenseType, maintIn)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	// Numeric-range validation. Pull from the request when the
	// field was provided, otherwise the existing row value (so a
	// PATCH that doesn't touch a field doesn't accidentally reject
	// a legacy value).
	check := planBounds{
		MaxActivations: p.MaxActivations, MaxSeats: p.MaxSeats,
		TrialDays: p.TrialDays, GraceDays: p.GraceDays,
		FloatingTimeout: p.FloatingTimeout,
		TokenTTLDays:    p.TokenTTLDays,
	}
	if req.MaxActivations != nil {
		check.MaxActivations = *req.MaxActivations
	}
	if req.MaxSeats != nil {
		check.MaxSeats = *req.MaxSeats
	}
	if req.TrialDays != nil {
		check.TrialDays = *req.TrialDays
	}
	if req.GraceDays != nil {
		check.GraceDays = *req.GraceDays
	}
	if req.FloatingTimeout != nil {
		check.FloatingTimeout = *req.FloatingTimeout
	}
	if req.TokenTTLDays != nil {
		check.TokenTTLDays = *req.TokenTTLDays
	}
	if err := validatePlanNumericBounds(check); err != nil {
		response.BadRequest(c, err.Error())
		return
	}

	// Only the columns this request carries are written. A whole-row
	// write would put the snapshot read above back, so an edit of an
	// unrelated field could silently restore update terms another
	// request had just changed — or wipe ones it had just set.
	cols := []string{}
	// Validated on the way in, as the create path does: an update
	// that skipped these could put a name or a slug on a plan that
	// could never have been created with one.
	if req.Name != nil {
		if err := apperr.ValidateName("name", *req.Name); err != nil {
			response.BadRequest(c, err.Message)
			return
		}
		p.Name = *req.Name
		cols = append(cols, "name")
	}
	if req.Slug != nil {
		if err := apperr.ValidateSlug(*req.Slug); err != nil {
			response.BadRequest(c, err.Message)
			return
		}
		p.Slug = *req.Slug
		cols = append(cols, "slug")
	}
	if req.LicenseType != nil {
		p.LicenseType = *req.LicenseType
		cols = append(cols, "license_type")
	}
	// The interval follows the licence type, so it is written
	// whenever either of them is in the request.
	if req.BillingInterval != nil || req.LicenseType != nil {
		cols = append(cols, "billing_interval")
	}
	p.BillingInterval = billingInterval
	// What the plan sold before this request, for the rollout fence
	// below.
	prevDays, prevRenewalDays, prevRenewalPrice := p.UpdatesDays, p.RenewalDays, p.StripeRenewalPriceID
	p.UpdatesDays, p.RenewalDays, p.StripeRenewalPriceID = maint.UpdatesDays, maint.RenewalDays, maint.StripeRenewalPriceID
	// The three travel together: normalising them depends on the
	// licence type, so a type change rewrites them too.
	if req.UpdatesDays != nil || req.RenewalDays != nil || req.StripeRenewalPriceID != nil || req.LicenseType != nil {
		cols = append(cols, "updates_days", "renewal_days", "stripe_renewal_price_id")
	}
	if req.MaxActivations != nil {
		p.MaxActivations = *req.MaxActivations
		cols = append(cols, "max_activations")
	}
	if req.MaxSeats != nil {
		p.MaxSeats = *req.MaxSeats
		cols = append(cols, "max_seats")
	}
	if req.TrialDays != nil {
		p.TrialDays = *req.TrialDays
		cols = append(cols, "trial_days")
	}
	if req.GraceDays != nil {
		p.GraceDays = *req.GraceDays
		cols = append(cols, "grace_days")
	}
	purchasePrice := p.StripePriceID
	if req.StripePriceID != nil {
		purchasePrice = strings.TrimSpace(*req.StripePriceID)
		// Only when this request sets it: a plan that already holds
		// some legacy value can still have its other fields edited.
		if err := validateStripePriceID("stripe_price_id", purchasePrice); err != nil {
			response.BadRequest(c, err.Error())
			return
		}
	}
	// Judged on the plan as it will stand: a price or an update period
	// added to a self sign-up plan is refused the same as the reverse.
	// Checked before the gating checks below, so an operator is told
	// the combination is not allowed before being sent to gate a feed
	// for it.
	selfSignup, signupCap, consentText := p.SelfSignup, p.SignupDailyCap, p.SignupConsentText
	if req.SelfSignup != nil {
		selfSignup = *req.SelfSignup
	}
	if req.SignupDailyCap != nil {
		signupCap = *req.SignupDailyCap
	}
	if req.SignupConsentText != nil {
		consentText = strings.TrimSpace(*req.SignupConsentText)
	}
	if err := validateSelfSignup(selfSignup, signupCap, consentText, purchasePrice, maint); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	if h.stripePricesTaken(c, purchasePrice, maint.StripeRenewalPriceID, p.ID) {
		return
	}
	// A plan that stops being a trial plan has no trials left to end,
	// so its fallback goes with the type unless this request names one,
	// which is then refused. Only a new value or a new type is checked:
	// an edit of some other field must not fail because the plan
	// already named has since been repriced. The expiry sweep checks it again anyway,
	// and expires the trial instead of moving it to a plan that no
	// longer qualifies.
	fallback := p.TrialFallbackPlanID
	if req.TrialFallbackPlanID != nil {
		fallback = strings.TrimSpace(*req.TrialFallbackPlanID)
	} else if licenseType != "trial" {
		fallback = ""
	}
	// Against the plan as stored: p already carries the request's type.
	if fallback != stored.TrialFallbackPlanID || licenseType != stored.LicenseType {
		if problem, err := h.trialFallbackProblem(c, p.ID, p.ProductID, licenseType, fallback); err != nil {
			response.Internal(c, err)
			return
		} else if problem != "" {
			response.BadRequest(c, problem)
			return
		}
	}
	// While the switch is off a replica that predates this version may
	// be running, and it enforces none of this: any write that leaves
	// the plan selling an update period or renewals is refused, not
	// only the one that starts them. Clearing them all is what an
	// operator does to make a rollback safe, so that stays allowed.
	termsChanged := maint.UpdatesDays != prevDays ||
		maint.RenewalDays != prevRenewalDays ||
		maint.StripeRenewalPriceID != prevRenewalPrice
	sellsTerms := maint.UpdatesDays > 0 || maint.RenewalDays > 0 || maint.StripeRenewalPriceID != ""
	if termsChanged && sellsTerms && h.maintenanceGated(c) {
		return
	}
	needsGatedFeed := maint.UpdatesDays > 0 || maint.StripeRenewalPriceID != ""
	if needsGatedFeed && h.feedNotGated(c, prod) {
		return
	}
	p.StripePriceID = purchasePrice
	if req.StripePriceID != nil {
		cols = append(cols, "stripe_price_id")
	}
	if req.SelfSignup != nil {
		p.SelfSignup = selfSignup
		cols = append(cols, "self_signup")
	}
	if req.SignupDailyCap != nil {
		p.SignupDailyCap = signupCap
		cols = append(cols, "signup_daily_cap")
	}
	if req.SignupConsentText != nil {
		p.SignupConsentText = consentText
		cols = append(cols, "signup_consent_text")
	}
	// Leaving the trial type clears it whatever the snapshot read: one
	// named meanwhile would otherwise fail the write on the constraint.
	if fallback != p.TrialFallbackPlanID || (req.LicenseType != nil && licenseType != "trial") {
		p.TrialFallbackPlanID = fallback
		cols = append(cols, "trial_fallback_plan_id")
	}
	if req.LicenseModel != nil {
		p.LicenseModel = *req.LicenseModel
		cols = append(cols, "license_model")
	}
	if req.FloatingTimeout != nil {
		p.FloatingTimeout = *req.FloatingTimeout
		cols = append(cols, "floating_timeout")
	}
	if req.TokenTTLDays != nil {
		p.TokenTTLDays = *req.TokenTTLDays
		cols = append(cols, "token_ttl_days")
	}
	if req.Active != nil {
		p.Active = *req.Active
		cols = append(cols, "active")
	}
	if req.SortOrder != nil {
		p.SortOrder = *req.SortOrder
		cols = append(cols, "sort_order")
	}
	// The bounds only mean something on a plan sold per seat, and are
	// only checked there; on any other plan a request's values are left
	// out rather than stored unchecked.
	if seat.PerSeat && (req.MinQuantity != nil || req.MaxQuantity != nil) {
		p.MinQuantity, p.MaxQuantity = seat.MinQuantity, seat.MaxQuantity
		cols = append(cols, "min_quantity", "max_quantity")
	}

	// A plan that trial plans name as their fallback stays one they can
	// move to: an edit that would make it refuse them (a price, an
	// update period, a new type) is refused instead, rather than their
	// trials quietly starting to expire. Decided in the write, under the
	// plan's lock, on the row as it reads there.
	terms := planTermsRequest{
		UpdatesDays:          req.UpdatesDays,
		RenewalDays:          req.RenewalDays,
		StripeRenewalPriceID: req.StripeRenewalPriceID,
		LicenseType:          req.LicenseType,
	}
	fallbackWrite := planFallbackWrite{
		Guard: req.StripePriceID != nil || terms.carried(),
	}
	if p.TrialFallbackPlanID != stored.TrialFallbackPlanID {
		fallbackWrite.Names = p.TrialFallbackPlanID
	}

	if h.beforeCutoffWrite != nil {
		h.beforeCutoffWrite()
	}
	if err := h.updatePlan(c, p, needsGatedFeed, typeChanged, terms, cols, fallbackWrite); err != nil {
		if trialFallbackRefused(c, err) || planTypeRefused(c, err) {
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			// Deleted after this handler read it.
			response.NotFound(c, "plan not found")
			return
		}
		var invalid *invalidTermsError
		if errors.As(err, &invalid) {
			response.BadRequest(c, invalid.msg)
			return
		}
		if errors.Is(err, store.ErrPlanHasLicenses) {
			response.Err(c, http.StatusConflict, "HAS_LICENSES",
				"cannot change the license type of a plan that has licenses; move them to another plan first")
			return
		}
		if errors.Is(err, store.ErrPlanHasKeylessTrials) {
			response.Err(c, http.StatusConflict, "HAS_KEYLESS_TRIALS",
				"cannot make a plan with keyless trials floating: their apps have no key to check out with; move them to another plan first")
			return
		}
		if feedGateRefused(c, err) {
			return
		}
		if isStripePriceConflict(err) {
			response.Err(c, http.StatusConflict, "STRIPE_PRICE_IN_USE", "stripe_price_id is already used by another plan")
			return
		}
		if store.IsSelfSignupPlanConflict(err) {
			response.BadRequest(c, "self_signup is only available on plans without a stripe_price_id, update period or renewals")
			return
		}
		if store.IsTrialFallbackPlanConflict(err) {
			response.BadRequest(c, "trial_fallback_plan_id is only available on trial plans, and cannot be the plan itself")
			return
		}
		if store.IsTrialFallbackMissing(err) {
			// Deleted after it was checked.
			response.BadRequest(c, "trial_fallback_plan_id: plan not found")
			return
		}
		if feedGateConflict(c, err) {
			return
		}
		if store.IsUniqueViolation(err) {
			response.Err(c, http.StatusConflict, "DUPLICATE", "plan slug already exists for this product")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "plan", EntityID: p.ID, Action: "updated",
		ActorType: "admin", ActorID: adminID(c),
	})
	response.OK(c, p)
}

// isStripePriceConflict recognises the partial unique index on
// feedGateConflict maps a violation of the feed-gating invariant,
// raised by the database when concurrent requests slipped past the
// handler checks, to the same 409 the checks answer.
func feedGateConflict(c *gin.Context, err error) bool {
	switch {
	case err == nil:
		return false
	case strings.Contains(err.Error(), "products_feed_gate_in_use"):
		response.Conflict(c, "BOUNDED_PLANS_EXIST",
			"update feeds must keep requiring the license key while a plan of this product sells an update period or renewals, or a license still has an update cutoff", nil)
	case strings.Contains(err.Error(), "plans_feed_not_gated"), strings.Contains(err.Error(), "licenses_feed_not_gated"):
		response.Conflict(c, "FEED_NOT_GATED",
			"an update period or renewals need the product's update feeds to require the license key (feed_license_required)", nil)
	default:
		return false
	}
	return true
}

// isStripePriceConflict recognises a duplicate write of
// plans.stripe_price_id. The read-before-write check in
// stripePriceTaken gives the friendly message; the index is what
// makes the invariant hold under concurrent writes.
func isStripePriceConflict(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "idx_plans_stripe_price_unique") ||
		strings.Contains(err.Error(), "plans_renewal_price_disjoint"))
}

// stripePricesTaken rejects a purchase price or renewal price that
// overlaps another mapping. Purchase prices are unique across plans
// (stripePriceTaken); on top of that, renewal prices and purchase
// prices must be disjoint: a replica that predates renewals resolves
// a session by its line-item price alone and would mint a license for
// the plan owning that price instead of extending the intended one.
func (h *AdminHandler) stripePricesTaken(c *gin.Context, purchasePrice, renewalPrice, exceptPlanID string) bool {
	if h.stripePriceTaken(c, purchasePrice, exceptPlanID) {
		return true
	}
	if purchasePrice != "" {
		if other, err := h.Store.FindPlanByStripeRenewalPrice(c, purchasePrice); err == nil && other.ID != exceptPlanID {
			response.Conflict(c, "STRIPE_PRICE_IN_USE",
				"stripe_price_id is the renewal price of plan \""+other.Name+"\"",
				gin.H{"plan_id": other.ID, "product_id": other.ProductID})
			return true
		}
	}
	if renewalPrice != "" {
		if renewalPrice == purchasePrice {
			response.Conflict(c, "STRIPE_PRICE_IN_USE",
				"stripe_renewal_price_id must differ from stripe_price_id", nil)
			return true
		}
		if other, err := h.Store.FindPlanByStripePrice(c, renewalPrice); err == nil && other.ID != exceptPlanID {
			response.Conflict(c, "STRIPE_PRICE_IN_USE",
				"stripe_renewal_price_id is the purchase price of plan \""+other.Name+"\"",
				gin.H{"plan_id": other.ID, "product_id": other.ProductID})
			return true
		}
	}
	return false
}

// stripePriceTaken rejects a Stripe price already mapped to another
// plan. Checkout sessions created outside Keygate (Payment Links)
// resolve their plan by price alone, so the mapping must be unique.
// Writes the 409 response itself and reports whether it did.
func (h *AdminHandler) stripePriceTaken(c *gin.Context, priceID, exceptPlanID string) bool {
	if priceID == "" {
		return false
	}
	other, err := h.Store.FindPlanByStripePrice(c, priceID)
	if err != nil || other.ID == exceptPlanID {
		return false
	}
	response.Conflict(c, "STRIPE_PRICE_IN_USE",
		"stripe_price_id is already used by plan \""+other.Name+"\"",
		gin.H{"plan_id": other.ID, "product_id": other.ProductID})
	return true
}

func (h *AdminHandler) DeletePlan(c *gin.Context) {
	id := c.Param("id")
	pid := h.Store.ProductOfAudited(c, "plan", id) // gone after the delete
	if err := h.Store.DeletePlanUnlessFallback(c, id); err != nil {
		if errors.Is(err, store.ErrPlanHasLicenses) {
			response.Err(c, http.StatusConflict, "HAS_LICENSES", "cannot delete plan with existing licenses")
			return
		}
		if trialFallbackRefused(c, err) {
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			response.NotFound(c, "plan not found")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "plan", EntityID: id, Action: "deleted",
		ActorType: "admin", ActorID: adminID(c), ProductID: pid,
	})
	response.NoContent(c)
}

// ─── Entitlements ───

func (h *AdminHandler) CreateEntitlement(c *gin.Context) {
	var req struct {
		PlanID               string `json:"plan_id" binding:"required"`
		Feature              string `json:"feature" binding:"required"`
		ValueType            string `json:"value_type" binding:"required"`
		Value                string `json:"value" binding:"required"`
		QuotaPeriod          string `json:"quota_period"`
		QuotaUnit            string `json:"quota_unit"`
		StripeMeterEventName string `json:"stripe_meter_event_name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "plan_id, feature, value_type, and value are required")
		return
	}

	switch req.ValueType {
	case "bool", "int", "string", "quota", "flag":
	default:
		response.BadRequest(c, "value_type must be bool, int, string, quota, or flag")
		return
	}
	value, period, err := normalizeFeatureValue(req.ValueType, req.Value, req.QuotaPeriod)
	if err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	req.Value, req.QuotaPeriod = value, period
	// binding:"required" only refuses an empty string, and the
	// feature name is what every lookup keys on: " api_calls" would
	// match nothing anyone asks for.
	if req.Feature = strings.TrimSpace(req.Feature); req.Feature == "" {
		response.BadRequest(c, "feature is required")
		return
	}
	// Meter event names only make sense for quota features — they
	// describe how to bill incremental usage. Reject early so a
	// boolean feature doesn't silently carry a useless field.
	if req.StripeMeterEventName != "" && req.ValueType != "quota" {
		response.BadRequest(c, "stripe_meter_event_name requires value_type=quota")
		return
	}

	e := &model.Entitlement{
		PlanID: req.PlanID, Feature: req.Feature,
		ValueType: req.ValueType, Value: req.Value,
		QuotaPeriod: req.QuotaPeriod, QuotaUnit: req.QuotaUnit,
		StripeMeterEventName: req.StripeMeterEventName,
	}
	if err := h.Store.CreateEntitlement(c, e); err != nil {
		switch {
		case store.IsUniqueViolation(err):
			response.Err(c, http.StatusConflict, "DUPLICATE", "entitlement already exists for this plan and feature")
		case store.IsForeignKeyViolation(err):
			response.NotFound(c, "plan not found")
		default:
			response.Internal(c, err)
		}
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "entitlement", EntityID: e.ID, Action: "created",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"plan_id": e.PlanID, "feature": e.Feature, "value": e.Value},
	})
	response.Created(c, e)
}

// quotaPeriods are the windows a quota counter resets on
// (store.CurrentPeriodKey). Empty means monthly.
var quotaPeriods = map[string]bool{"hourly": true, "daily": true, "monthly": true, "yearly": true}

// featureValueTypes are the shapes a plan entitlement may take; an
// addon uses the same set without "flag".
var featureValueTypes = map[string]bool{"bool": true, "int": true, "string": true, "quota": true, "flag": true}

// normalizeFeatureValue checks that a value can be read back as the
// type it claims, and returns it in the shape the readers expect.
// Nothing downstream re-checks it, and the failures are silent in the
// worst direction: a quota whose value is not a number parses as 0
// (the error is dropped in service/usage.go), and 0 means "no limit"
// — the customer would get the feature with no cap at all, the
// opposite of what was sold. A bool that is not exactly "true" reads
// as false, and a period nobody recognises quietly becomes monthly.
//
// The trimmed value is returned rather than only checked, because the
// readers do not trim either: strconv.ParseInt(" 10 ") fails just as
// "ten" does, so accepting a value with spaces and storing it as
// typed would put the same 0 in the same place.
//
// The period is returned for the same reason and cleared when the
// feature is not a quota — as normalizeMaintenance clears a plan's
// update terms when it is not perpetual. Refusing instead would mean
// an addon that once was a quota could not be turned into anything
// else without a second request to clear a field the form no longer
// shows.
func normalizeFeatureValue(valueType, value, quotaPeriod string) (string, string, error) {
	value = strings.TrimSpace(value)
	quotaPeriod = strings.TrimSpace(quotaPeriod)
	switch valueType {
	case "bool", "flag":
		if value != "true" && value != "false" {
			return "", "", errors.New("value for a " + valueType + " feature must be \"true\" or \"false\"")
		}
	case "int", "quota":
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return "", "", errors.New("value for a " + valueType + " feature must be a whole number")
		}
		if n < 0 {
			return "", "", errors.New("value for a " + valueType + " feature cannot be negative")
		}
	}
	if valueType != "quota" {
		return value, "", nil
	}
	if quotaPeriod != "" && !quotaPeriods[quotaPeriod] {
		return "", "", errors.New("quota_period must be hourly, daily, monthly, or yearly")
	}
	return value, quotaPeriod, nil
}

func (h *AdminHandler) UpdateEntitlement(c *gin.Context) {
	e, err := h.Store.FindEntitlementByID(c, c.Param("id"))
	if err != nil {
		response.NotFound(c, "entitlement not found")
		return
	}
	var req struct {
		Feature              *string `json:"feature"`
		ValueType            *string `json:"value_type"`
		Value                *string `json:"value"`
		QuotaPeriod          *string `json:"quota_period"`
		QuotaUnit            *string `json:"quota_unit"`
		StripeMeterEventName *string `json:"stripe_meter_event_name"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request body")
		return
	}
	if req.Feature != nil {
		e.Feature = *req.Feature
	}
	if req.ValueType != nil {
		e.ValueType = *req.ValueType
	}
	if req.Value != nil {
		e.Value = *req.Value
	}
	if req.QuotaPeriod != nil {
		e.QuotaPeriod = *req.QuotaPeriod
	}
	if req.QuotaUnit != nil {
		e.QuotaUnit = *req.QuotaUnit
	}
	if req.StripeMeterEventName != nil {
		e.StripeMeterEventName = *req.StripeMeterEventName
	}
	// Same gate as CreateEntitlement: meter wiring requires quota
	// semantics, checked on the merged row, so a quota turned into
	// another type is refused while it keeps its meter. Not cleared
	// for the caller: usage recorded and not yet sent to Stripe is sent
	// under the meter, and dropped once it is gone, which the caller
	// does knowingly by clearing it in the same request.
	if e.StripeMeterEventName != "" && e.ValueType != "quota" {
		response.BadRequest(c, "stripe_meter_event_name requires value_type=quota; clearing it (\"stripe_meter_event_name\": \"\") drops usage not yet sent to Stripe")
		return
	}
	// Against the merged row, not the fields this request happened to
	// carry: changing only the value of a quota, or only the type of
	// an entitlement, has to leave a pair that still reads back.
	if !featureValueTypes[e.ValueType] {
		response.BadRequest(c, "value_type must be bool, int, string, quota, or flag")
		return
	}
	if strings.TrimSpace(e.Feature) == "" {
		response.BadRequest(c, "feature is required")
		return
	}
	e.Feature = strings.TrimSpace(e.Feature)
	value, period, verr := normalizeFeatureValue(e.ValueType, e.Value, e.QuotaPeriod)
	if verr != nil {
		response.BadRequest(c, verr.Error())
		return
	}
	e.Value, e.QuotaPeriod = value, period

	if err := h.Store.UpdateEntitlement(c, e); err != nil {
		if store.IsUniqueViolation(err) {
			response.Err(c, http.StatusConflict, "DUPLICATE", "entitlement already exists for this plan and feature")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "entitlement", EntityID: e.ID, Action: "updated",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"feature": e.Feature, "value": e.Value},
	})
	response.OK(c, e)
}

func (h *AdminHandler) DeleteEntitlement(c *gin.Context) {
	pid := h.Store.ProductOfAudited(c, "entitlement", c.Param("id")) // gone after the delete
	if err := h.Store.DeleteEntitlement(c, c.Param("id")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			response.NotFound(c, "entitlement not found")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "entitlement", EntityID: c.Param("id"), Action: "deleted",
		ActorType: "admin", ActorID: adminID(c), ProductID: pid,
	})
	response.NoContent(c)
}

// ─── API Keys ───

func (h *AdminHandler) ListAPIKeys(c *gin.Context) {
	page := listPage(c)
	keys, total, err := h.Store.ListAPIKeys(c, c.Query("product_id"), c.Query("search"), page)
	if err != nil {
		response.Internal(c, err)
		return
	}
	listOK(c, "api_keys", keys, total, page)
}

func (h *AdminHandler) CreateAPIKey(c *gin.Context) {
	// product_id is OPTIONAL: leave empty for system-wide keys. A key
	// with licenses:write or releases:write may be bound to one product;
	// an admin key may not.
	var req struct {
		ProductID string   `json:"product_id"`
		Name      string   `json:"name" binding:"required"`
		Scopes    []string `json:"scopes"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "name is required")
		return
	}
	if req.ProductID != "" {
		if _, err := h.Store.FindProductByID(c, req.ProductID); err != nil {
			response.NotFound(c, "product not found")
			return
		}
	}
	if err := apperr.ValidateName("name", req.Name); err != nil {
		response.BadRequest(c, err.Message)
		return
	}
	// Scope validation: reject typos at the boundary so an
	// unintentional `licneses:write` doesn't become a useless key
	// that's silently locked out of every route. Empty scopes are
	// allowed and produce a fail-closed key (caller may want to set
	// scopes later via rotate or by re-creating).
	if err := validateScopes(req.Scopes); err != nil {
		response.BadRequest(c, err.Error())
		return
	}
	// The admin scope reaches every product's catalogue, settings and
	// keys, so a product binding on it could never hold: such a key
	// could simply mint an unbound one. Only the narrow scopes bind.
	if req.ProductID != "" && slices.Contains(req.Scopes, model.ScopeAdmin) {
		response.BadRequest(c, "an admin key spans every product; leave product_id empty, or bind a licenses:write or releases:write key instead")
		return
	}

	rawKey := store.GenerateRawAPIKey()
	prefix := rawKey[:12]
	if req.Scopes == nil {
		req.Scopes = []string{}
	}

	ak := &model.APIKey{
		ProductID: req.ProductID,
		Name:      req.Name,
		Prefix:    prefix,
		Scopes:    req.Scopes,
	}
	if err := h.Store.CreateAPIKey(c, ak, rawKey); err != nil {
		if store.IsForeignKeyViolation(err) {
			// The product it is bound to was deleted after it was checked.
			response.NotFound(c, "product not found")
			return
		}
		response.Internal(c, err)
		return
	}

	h.Store.Audit(c, &model.AuditLog{
		Entity: "api_key", EntityID: ak.ID, Action: "created",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"name": req.Name, "product_id": req.ProductID, "scopes": req.Scopes},
	})

	response.Created(c, gin.H{
		"id":         ak.ID,
		"product_id": ak.ProductID,
		"name":       ak.Name,
		"key":        rawKey,
		"prefix":     prefix,
		"scopes":     ak.Scopes,
		"created_at": ak.CreatedAt,
	})
}

// planBounds carries the numeric fields that share the same range
// rules across CreatePlan + UpdatePlan, so both paths can share one
// validator. Zero is allowed everywhere (interpreted as "no limit"
// or "use the column default"); negative is always invalid; upper
// bounds are sized to "more than any plausible plan" so legitimate
// callers don't trip them.
type planBounds struct {
	MaxActivations  int
	MaxSeats        int
	TrialDays       int
	GraceDays       int
	FloatingTimeout int // minutes
	TokenTTLDays    int // 0 = server default
}

// perSeatFields are the fields that sell a plan by the seat.
type perSeatFields struct {
	PerSeat     bool
	MinQuantity int
	MaxQuantity int
}

// normalizePerSeat checks the per-seat fields against the plan's licence
// type and returns the max_seats the plan stores with them. A plan sold
// per seat keeps 1 there on a product with seats and 0 on one without:
// it holds the seats bought, and a replica that predates per-seat plans
// reads 1 as the owner alone rather than 0 as no limit (see
// model.Plan.MaxSeats). A plan not sold per seat keeps the max_seats it
// was given, and its bounds are not checked: nothing reads them.
func normalizePerSeat(licenseType, productType string, f perSeatFields, maxSeats int) (int, error) {
	if !f.PerSeat {
		return maxSeats, nil
	}
	switch {
	case licenseType != "subscription":
		return 0, errors.New("per_seat is only available on subscription plans")
	case f.MinQuantity < 1:
		return 0, errors.New("min_quantity must be 1 or more")
	case f.MaxQuantity < f.MinQuantity:
		return 0, errors.New("max_quantity cannot be less than min_quantity")
	case f.MaxQuantity > model.MaxPlanQuantity:
		return 0, fmt.Errorf("max_quantity cannot exceed %d", model.MaxPlanQuantity)
	}
	if model.ProductSupports(productType, model.CapSeats) {
		return 1, nil
	}
	return 0, nil
}

// maxPlanSeats is the owner plus 100000 members. max_seats counts the
// owner since migration 20261025_seats_include_owner, which raised a
// plan at the old cap of 100000 to 100001: that plan must still save.
const maxPlanSeats = 100001

func validatePlanNumericBounds(b planBounds) error {
	switch {
	case b.MaxActivations < 0:
		return fmt.Errorf("max_activations cannot be negative")
	case b.MaxActivations > 10000:
		return fmt.Errorf("max_activations cannot exceed 10000")
	case b.MaxSeats < 0:
		return fmt.Errorf("max_seats cannot be negative")
	case b.MaxSeats > maxPlanSeats:
		return fmt.Errorf("max_seats cannot exceed %d", maxPlanSeats)
	case b.TrialDays < 0:
		return fmt.Errorf("trial_days cannot be negative")
	case b.TrialDays > 365:
		return fmt.Errorf("trial_days cannot exceed 365")
	case b.GraceDays < 0:
		return fmt.Errorf("grace_days cannot be negative")
	case b.GraceDays > 365:
		return fmt.Errorf("grace_days cannot exceed 365")
	case b.FloatingTimeout < 0:
		return fmt.Errorf("floating_timeout cannot be negative")
	case b.FloatingTimeout > 1440:
		return fmt.Errorf("floating_timeout cannot exceed 1440 minutes (1 day)")
	case b.TokenTTLDays < 0:
		return fmt.Errorf("token_ttl_days cannot be negative")
	case b.TokenTTLDays > 365:
		return fmt.Errorf("token_ttl_days cannot exceed 365")
	}
	return nil
}

// validateSelfSignup checks a plan's self sign-up settings against the
// rest of the plan. Self sign-up hands out licences for nothing, so it
// is refused on a plan that has a price; and an update period needs
// the gating checks a sale gets, so a plan selling one can't take it.
func validateSelfSignup(on bool, dailyCap int, consentText, stripePriceID string, maint maintenanceFields) error {
	switch {
	case dailyCap < 0:
		return fmt.Errorf("signup_daily_cap cannot be negative")
	case dailyCap > 100000:
		return fmt.Errorf("signup_daily_cap cannot exceed 100000")
	case utf8.RuneCountInString(consentText) > 500:
		return fmt.Errorf("signup_consent_text cannot exceed 500 characters")
	}
	if !on {
		return nil
	}
	switch {
	case stripePriceID != "":
		return fmt.Errorf("self_signup is only available on plans without a stripe_price_id")
	case maint.UpdatesDays > 0 || maint.RenewalDays > 0 || maint.StripeRenewalPriceID != "":
		return fmt.Errorf("self_signup is not available on plans that sell an update period or renewals")
	}
	return nil
}

// trialFallbackProblem says why targetID cannot be the plan that the
// trial licences of plan planID (of productID, of licenseType) move to
// when their trial ends, or "" when it can. An empty targetID means
// none, which is always fine. err is a failed lookup, not a refusal.
func (h *AdminHandler) trialFallbackProblem(c *gin.Context, planID, productID, licenseType, targetID string) (string, error) {
	if targetID == "" {
		return "", nil
	}
	if licenseType != "trial" {
		return "trial_fallback_plan_id is only available on trial plans", nil
	}
	if targetID == planID {
		return "trial_fallback_plan_id cannot be the plan itself", nil
	}
	target, err := h.Store.FindPlanByID(c, targetID)
	if errors.Is(err, sql.ErrNoRows) {
		return "trial_fallback_plan_id: plan not found", nil
	}
	if err != nil {
		return "", err
	}
	if why := target.TrialFallbackRefusal(productID); why != "" {
		return "trial_fallback_plan_id " + why, nil
	}
	return "", nil
}

// trialFallbackRefused answers what the trial fallback checks made under
// lock refused, and reports whether it did: 409 TRIAL_FALLBACK_IN_USE,
// naming the trial plans, for a plan they fall back to; 400 for a
// fallback that cannot be one.
func trialFallbackRefused(c *gin.Context, err error) bool {
	var inUse *store.TrialFallbackInUseError
	if errors.As(err, &inUse) {
		quoted := make([]string, len(inUse.Plans))
		for i, name := range inUse.Plans {
			quoted[i] = strconv.Quote(name)
		}
		which := "trial plan " + quoted[0]
		if len(quoted) > 1 {
			which = "trial plans " + strings.Join(quoted, ", ")
		}
		response.Conflict(c, "TRIAL_FALLBACK_IN_USE",
			"this plan is the fallback of "+which+"; while it is, it must stay free and cannot become a trial or be deleted",
			gin.H{"plans": inUse.Plans})
		return true
	}
	var refused *store.TrialFallbackRefusedError
	if errors.As(err, &refused) {
		response.BadRequest(c, refused.Error())
		return true
	}
	return false
}

// validateScopes rejects unknown scope strings. Keeping the check at
// the boundary catches typos that would otherwise produce a silently
// powerless key.
func validateScopes(scopes []string) error {
	for _, s := range scopes {
		if !model.IsValidScope(s) {
			return fmt.Errorf("unknown scope %q (valid: %v)", s, model.AllScopes())
		}
	}
	return nil
}

// RotateAPIKey generates a new secret for an existing key. The old
// secret stops working immediately — pre-launch we don't ship a
// grace period because rolling two valid secrets at once doubles the
// blast radius if either leaks during the rotation window.
//
// The key ID is stable so callers can update their config without
// touching the row's name / scopes / product_id.
func (h *AdminHandler) RotateAPIKey(c *gin.Context) {
	id := c.Param("id")
	ak, err := h.Store.FindAPIKeyByID(c, id)
	if err != nil {
		response.NotFound(c, "api key not found")
		return
	}
	rawKey := store.GenerateRawAPIKey()
	prefix := rawKey[:12]
	if err := h.Store.RotateAPIKey(c, ak.ID, rawKey, prefix); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			response.NotFound(c, "api key not found")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "api_key", EntityID: ak.ID, Action: "rotated",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"name": ak.Name},
	})
	response.OK(c, gin.H{
		"id":     ak.ID,
		"name":   ak.Name,
		"key":    rawKey,
		"prefix": prefix,
		"scopes": ak.Scopes,
	})
}

func (h *AdminHandler) DeleteAPIKey(c *gin.Context) {
	id := c.Param("id")
	pid := h.Store.ProductOfAudited(c, "api_key", id) // gone after the delete
	if err := h.Store.DeleteAPIKey(c, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			response.NotFound(c, "api key not found")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "api_key", EntityID: id, Action: "deleted",
		ActorType: "admin", ActorID: adminID(c), ProductID: pid,
	})
	response.NoContent(c)
}

// ─── Licenses ───

// licenseSortColumns is what ?sort= accepts on the license list. Only
// columns the table actually shows are here: a sort the dashboard
// cannot express is a column nobody can read the result of.
//
// Product and plan are joined by name rather than id so the order
// matches what is on screen, and status sorts alphabetically because
// its stored values have no rank worth inventing one for.
var licenseSortColumns = map[string]sortCol{
	"created_at": {Expr: "license.created_at", Desc: true},
	// Soonest first. Asked to order by expiry and not told which way,
	// the question behind it is which licenses are about to lapse,
	// not which ones run longest. The dashboard's first click on this
	// column sends asc for the same reason; leaving the two disagreeing
	// would mean a direct API caller got the opposite answer.
	"valid_until": {Expr: "license.valid_until"},
	"email":       {Expr: "lower(license.email)"}, // case-insensitive, like every email lookup
	"status":      {Expr: "license.status"},
	"product":     {Expr: "product.name"},
	"plan":        {Expr: "plan.name"},
}

func (h *AdminHandler) ListLicenses(c *gin.Context) {
	productID, ok := keyProductFilter(c, c.Query("product_id"))
	if !ok {
		return
	}
	page := listPage(c)
	order, ok := listSort(c, licenseSortColumns, "created_at")
	if !ok {
		return
	}
	licenses, total, err := h.Store.ListLicenses(c, store.LicenseListFilter{
		ProductID:           productID,
		Status:              c.Query("status"),
		Search:              c.Query("search"),
		ExternalCustomerID:  c.Query("external_customer_id"),
		ExternalWorkspaceID: c.Query("external_workspace_id"),
		Sort:                order,
		Offset:              page.Offset,
		Limit:               page.Limit,
	})
	if err != nil {
		response.Internal(c, err)
		return
	}
	// Only the tail of each key travels with the list — enough for an
	// admin to tell two rows apart, useless to anyone who intercepts
	// the payload. The key itself comes from RevealLicenseKey.
	hints, prefixes := h.licenseKeyHints(licenses)
	model.FillLimits(licenses...)
	listOK(c, "licenses", licenses, total, page, gin.H{"license_key_hints": hints, "license_key_prefixes": prefixes})
}

func (h *AdminHandler) GetLicense(c *gin.Context) {
	id := c.Param("id")
	l, err := h.Store.FindLicenseByIDWithCounts(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}
	if !requireKeyProductScope(c, l.ProductID) {
		return
	}
	// The licence's own fields stay at the top level — clients read
	// .plan_id and .status straight off this object, and the only
	// deliberate break here is that license_key is gone. The hint
	// rides alongside them; the key itself is one explicit request
	// away via RevealLicenseKey.
	model.FillLimits(l)
	if err := h.Store.FillMemberEmails(c, l.Activations); err != nil {
		response.Internal(c, err)
		return
	}
	out := licenseWithHint{License: l, KeyUsable: true}
	out.LicenseKeyPrefix, out.LicenseKeyHint = h.licenseKeyHint(l)
	if err := service.LicenseUsable(l); err != nil {
		out.KeyUsable, out.KeyUnusableReason = false, apperrCode(err)
	}
	response.OK(c, out)
}

func (h *AdminHandler) CreateLicense(c *gin.Context) {
	var req struct {
		ProductID           string `json:"product_id" binding:"required"`
		PlanID              string `json:"plan_id" binding:"required"`
		Email               string `json:"email" binding:"required"`
		Notes               string `json:"notes"`
		ExternalCustomerID  string `json:"external_customer_id"`
		ExternalWorkspaceID string `json:"external_workspace_id"`
		// ValidUntil sets an explicit expiry (RFC 3339). Empty means the
		// plan decides: trial plans get now+trial_days, everything else
		// is perpetual. When set it wins over the trial default.
		ValidUntil string `json:"valid_until"`
		Quantity   *int   `json:"quantity"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "product_id, plan_id, and email are required")
		return
	}
	if req.Quantity != nil && (*req.Quantity < 1 || *req.Quantity > model.MaxPlanQuantity) {
		response.BadRequest(c, fmt.Sprintf("quantity must be between 1 and %d", model.MaxPlanQuantity))
		return
	}
	// API-key scoping first: a key bound to product A can't mint a
	// license for product B even if it carries licenses:write, and
	// must not learn from the lookups below whether B's plans exist.
	if !requireKeyProductScope(c, req.ProductID) {
		return
	}

	// Kept as typed otherwise (lookups ignore case), but never padded.
	req.Email = strings.TrimSpace(req.Email)
	if appErr := apperr.ValidateEmail(req.Email); appErr != nil {
		response.BadRequest(c, appErr.Message)
		return
	}
	// External IDs are opaque to Keygate but we cap their length to
	// keep them index-friendly. 256 chars is comfortably above what
	// any real identifier scheme produces (UUIDs, Stripe IDs, etc).
	if len(req.ExternalCustomerID) > 256 {
		response.BadRequest(c, "external_customer_id must be ≤ 256 chars")
		return
	}
	if len(req.ExternalWorkspaceID) > 256 {
		response.BadRequest(c, "external_workspace_id must be ≤ 256 chars")
		return
	}

	var validUntil *time.Time
	if req.ValidUntil != "" {
		ts, err := time.Parse(time.RFC3339, req.ValidUntil)
		if err != nil {
			response.BadRequest(c, "valid_until must be an RFC 3339 timestamp")
			return
		}
		if !ts.After(time.Now()) {
			response.BadRequest(c, "valid_until must be in the future")
			return
		}
		validUntil = &ts
	}

	// Look up plan first to determine license type and set appropriate fields
	plan, err := h.Store.FindPlanByID(c, req.PlanID)
	if err != nil {
		response.NotFound(c, "plan not found")
		return
	}
	// Plan/product consistency: a plan belongs to exactly one product
	// (plans.product_id is FK + NOT NULL). Accepting a mismatched
	// req.ProductID would persist a license whose product_id points
	// at a product whose plans don't include this one — that breaks
	// capability gating, billing routing, and every downstream join.
	if plan.ProductID != req.ProductID {
		response.Err(c, http.StatusBadRequest, "PLAN_PRODUCT_MISMATCH",
			"plan does not belong to the requested product")
		return
	}
	status := model.StatusActive
	if plan.LicenseType == "trial" {
		status = model.StatusTrialing
	}
	quantity := 1
	if plan.PerSeat {
		if req.Quantity != nil {
			if *req.Quantity < plan.MinQuantity || *req.Quantity > plan.MaxQuantity {
				response.Conflict(c, "QUANTITY_OUT_OF_RANGE",
					fmt.Sprintf("this license's plan sells %d to %d seats", plan.MinQuantity, plan.MaxQuantity),
					gin.H{"min": plan.MinQuantity, "max": plan.MaxQuantity})
				return
			}
			quantity = *req.Quantity
		} else {
			quantity = max(1, plan.MinQuantity)
		}
	} else if req.Quantity != nil && *req.Quantity > 1 {
		response.Conflict(c, "NOT_PER_SEAT", "this license's plan is not sold per seat", nil)
		return
	}

	key, err := h.Store.NewLicenseKey(c, req.ProductID)
	if err != nil {
		response.Internal(c, err)
		return
	}

	l := &model.License{
		ProductID:           req.ProductID,
		PlanID:              req.PlanID,
		Email:               req.Email,
		LicenseKey:          key,
		Status:              status,
		Notes:               req.Notes,
		ExternalCustomerID:  req.ExternalCustomerID,
		ExternalWorkspaceID: req.ExternalWorkspaceID,
		Quantity:            quantity,
	}

	// Set valid_until: an explicit request value wins, otherwise trial
	// plans default to now+trial_days and other plans stay perpetual.
	if validUntil != nil {
		l.ValidUntil = validUntil
	} else if plan.LicenseType == "trial" && plan.TrialDays > 0 {
		until := time.Now().Add(time.Duration(plan.TrialDays) * 24 * time.Hour)
		l.ValidUntil = &until
	}
	// A bounded update period is only enforceable once every replica
	// runs a version that knows about it, so it is issued under the
	// same switch as plan configuration, manual cutoffs and checkout.
	// The database trigger still fills the period for writes this
	// build cannot gate (a replica on the previous version), where a
	// missing cutoff would mean updates for life forever.
	if updates := plan.InitialUpdatesUntil(time.Now()); updates != nil {
		if h.maintenanceGated(c) {
			return
		}
		// The same wait a bounded plan or a manual cutoff serves: a
		// period issued now would be skippable through a copy of the
		// public feed until the links in it expire.
		prod, err := h.Store.FindProductByID(c, l.ProductID)
		if err != nil {
			response.Internal(c, err)
			return
		}
		if h.feedNotGated(c, prod) {
			return
		}
		l.UpdatesUntil = updates
	}
	l.UpdatesTermsSet = true

	// Create license and subscription in a single transaction to prevent orphan records
	if err := h.Store.CreateLicenseWithSubscription(c, l, plan); err != nil {
		// The product's feeds went public between the check above and
		// this write.
		if errors.Is(err, store.ErrUpdatePeriodNotEnforceable) {
			response.Conflict(c, "FEED_NOT_GATED",
				"the product's update feeds no longer require the license key, so a license with an update period cannot be issued for it",
				gin.H{"product_id": l.ProductID})
			return
		}
		if errors.Is(err, store.ErrPlanChanged) {
			response.Conflict(c, "PLAN_CHANGED",
				"the plan's license type changed while this license was being created; reload and try again", nil)
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			// The plan or the product was deleted meanwhile (see
			// store.LockReferencedRowsIn).
			response.NotFound(c, "plan not found")
			return
		}
		response.Internal(c, err)
		return
	}

	changes := map[string]any{"email": req.Email, "plan_id": req.PlanID}
	if quantity > 1 {
		changes["quantity"] = quantity
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: l.ID, Action: "created",
		ActorType: "admin", ActorID: adminID(c),
		Changes: changes,
	})

	if h.Webhook != nil {
		h.Webhook.Dispatch(c, l.ProductID, "license.created", map[string]any{
			"license_id": l.ID, "email": req.Email, "plan_id": req.PlanID,
		})
	}

	// Email the customer their new license key. Best-effort: SMTP failure
	// is logged inside SendLicenseCreated but doesn't fail the API call —
	// the license is already persisted, and admin can resend manually.
	if h.Email != nil {
		productName, downloadURL := "", ""
		if prod, err := h.Store.FindProductByID(c, l.ProductID); err == nil {
			productName, downloadURL = prod.Name, prod.DownloadURL
		}
		h.Email.SendLicenseCreated(req.Email, productName, plan.Name, l.LicenseKey, downloadURL)
	}

	// The key is returned exactly here: the admin explicitly created
	// this license and needs to pass the key to the customer. Every
	// later read goes through RevealLicenseKey and is audited.
	c.Header("Cache-Control", "no-store")
	response.Created(c, licenseWithKey{License: l, LicenseKey: h.Store.DecryptLicenseKey(l)})
}

// licenseWithKey re-attaches the credential to a license payload for
// the few responses allowed to carry it. model.License hides the field
// so it can never leak by accident; opting in is deliberate and local.
type licenseWithKey struct {
	*model.License
	LicenseKey string `json:"license_key"`
}

// licenseWithHint is a licence payload with the last four characters of
// its key attached, for the detail view.
type licenseWithHint struct {
	*model.License
	LicenseKeyHint string `json:"license_key_hint"`
	// LicenseKeyPrefix is the key's first segment, the prefix of the
	// product when it was issued; empty for an imported key.
	LicenseKeyPrefix string `json:"license_key_prefix"`
	// KeyUsable says whether the key works right now (the activation
	// rule); KeyUnusableReason is its error code when not. The admin UI
	// offers to resend the key only when it works.
	KeyUsable         bool   `json:"key_usable"`
	KeyUnusableReason string `json:"key_unusable_reason,omitempty"`
}

// apperrCode is the machine-readable code of an apperr error, or
// "LICENSE_INVALID" for any other.
func apperrCode(err error) string {
	var ae *apperr.AppError
	if errors.As(err, &ae) {
		return ae.Code
	}
	return "LICENSE_INVALID"
}

// licenseKeyHint is the last four characters of a key — a row label,
// not a credential — and the prefix of the product that issued it.
func (h *AdminHandler) licenseKeyHint(l *model.License) (prefix, hint string) {
	return keyHint(h.Store.DecryptLicenseKey(l))
}

// keyHint is a key's prefix and last four characters.
func keyHint(key string) (prefix, hint string) {
	r := []rune(key)
	if len(r) <= 4 {
		return "", string(r)
	}
	return license.KeyPrefix(key), string(r[len(r)-4:])
}

// licenseKeyHints maps license ids to the last four characters of their
// keys, and to the keys' prefixes where they have one.
func (h *AdminHandler) licenseKeyHints(licenses []*model.License) (hints, prefixes map[string]string) {
	hints = make(map[string]string, len(licenses))
	prefixes = make(map[string]string, len(licenses))
	for _, l := range licenses {
		prefix, hint := h.licenseKeyHint(l)
		if hint != "" {
			hints[l.ID] = hint
		}
		if prefix != "" {
			prefixes[l.ID] = prefix
		}
	}
	return hints, prefixes
}

// RevealLicenseKey returns one plaintext license key.
// GET /api/v1/admin/licenses/:id/key
//
// Split out from the list and detail payloads so that browsing the
// dashboard, exporting a report, or holding a licenses:write API key
// does not spray every customer's credential across logs, proxies and
// browser caches. Each reveal is a deliberate act and is audited.
func (h *AdminHandler) RevealLicenseKey(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	l, err := h.Store.FindLicenseByID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}

	key := h.Store.DecryptLicenseKey(l)
	if key == "" {
		// Ciphertext unreadable or the master key is gone —
		// DecryptLicenseKey has already logged it and bumped the metric.
		response.Err(c, http.StatusServiceUnavailable, "LICENSE_KEY_UNAVAILABLE",
			"license key could not be decrypted")
		return
	}

	// The audit records that a reveal happened, never the key.
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: l.ID, Action: "key_revealed",
		ActorType: "admin", ActorID: adminID(c), IPAddress: c.ClientIP(),
		Changes: map[string]any{"email": l.Email},
	})

	c.Header("Cache-Control", "no-store")
	response.OK(c, gin.H{"license_key": key})
}

// ResendLicenseEmail mails the customer their key again, for when the
// original send was lost: SMTP was down when the license was created,
// the mail hit a spam folder, or the customer deleted it.
//
// The recipient is never taken from the request body. This endpoint
// puts a license key in an inbox, so letting the caller name the
// address would turn the admin API into a way to post somebody else's
// key wherever they liked. It is the address on the license or
// nothing.
//
// The mail is queued rather than sent inline. An SMTP server that
// accepts the connection and then stalls would otherwise hold this
// HTTP request open for the full session timeout, and a send that
// failed would simply be gone. Queued, it retries with backoff and
// survives a restart, which is the whole point of a resend button.
func (h *AdminHandler) ResendLicenseEmail(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	l, err := h.Store.FindLicenseByID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}
	if l.Email == "" {
		response.Err(c, http.StatusConflict, "NO_EMAIL",
			"this license has no email address on file")
		return
	}
	// Only a key that works goes out — the rule activation applies. The
	// mail tells the customer their licence is ready, and a revoked or
	// suspended licence's key must not be posted at all.
	if err := service.LicenseUsable(l); err != nil {
		response.Err(c, http.StatusConflict, "LICENSE_NOT_USABLE",
			"this license's key does not work right now ("+apperrCode(err)+"), so it is not sent")
		return
	}
	if h.Email == nil || !h.Email.IsConfigured() {
		response.Err(c, http.StatusConflict, "SMTP_NOT_CONFIGURED",
			"SMTP is not configured on this server, so no mail can be sent")
		return
	}

	key := h.Store.DecryptLicenseKey(l)
	if key == "" {
		// Ciphertext unreadable or the master key is gone —
		// DecryptLicenseKey has already logged it and bumped the metric.
		response.Err(c, http.StatusServiceUnavailable, "LICENSE_KEY_UNAVAILABLE",
			"license key could not be decrypted")
		return
	}

	productName, planName, downloadURL := "", "", ""
	if l.Product != nil {
		productName, downloadURL = l.Product.Name, l.Product.DownloadURL
	}
	if l.Plan != nil {
		planName = l.Plan.Name
	}
	subject, body := h.Email.RenderLicenseCreated(productName, planName, key, downloadURL)
	if err := h.Store.EnqueueEmail(c, l.Email, subject, body); err != nil {
		response.Err(c, http.StatusInternalServerError, "EMAIL_QUEUE_FAILED",
			"could not queue the email")
		return
	}

	// Audited with the same weight as a reveal: both put the key
	// somewhere a person can read it.
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: l.ID, Action: "key_emailed",
		ActorType: "admin", ActorID: adminID(c), IPAddress: c.ClientIP(),
		Changes: map[string]any{"email": l.Email},
	})

	response.OK(c, gin.H{"queued": true, "email": l.Email})
}

func (h *AdminHandler) RevokeLicense(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	if err := h.Store.RevokeLicense(c, id); err != nil {
		if errors.Is(err, store.ErrLicenseNotFound) {
			response.NotFound(c, err.Error())
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "revoked",
		ActorType: "admin", ActorID: adminID(c),
	})
	if h.Webhook != nil {
		if lic, err := h.Store.FindLicenseByID(c, id); err == nil {
			h.Webhook.Dispatch(c, lic.ProductID, "license.revoked", map[string]any{
				"license_id": id, "email": lic.Email,
			})
		}
	}
	response.OK(c, gin.H{"status": "revoked"})
}

// DeleteLicense deletes a licence for good, to clear away test and
// hand-made licences that would otherwise linger as "revoked". Only a
// licence already revoked or expired, and never one with a payment,
// checkout or update period on record, can be deleted (see
// store.DeleteLicense); the rest are revoked and stay.
//
// The route is admin-only, unlike the licence lifecycle actions that
// licenses:write keys reach: those keys are for merchant backends, and a
// leaked one must not be able to erase licences and their history.
//
// DELETE /admin/licenses/:id
func (h *AdminHandler) DeleteLicense(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	lic, err := h.Store.DeleteLicense(c, id)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrLicenseNotFound):
			response.NotFound(c, err.Error())
		case errors.Is(err, store.ErrLicenseNotRevoked):
			response.Err(c, http.StatusConflict, "LICENSE_NOT_REVOKED", err.Error())
		case errors.Is(err, store.ErrLicenseNotDeletable):
			response.Err(c, http.StatusConflict, "LICENSE_NOT_DELETABLE", err.Error())
		default:
			response.Internal(c, err)
		}
		return
	}
	_, hint := h.licenseKeyHint(lic)
	// ProductID is set here: the audit writer would look it up from the
	// licence, which is gone.
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "deleted",
		ActorType: "admin", ActorID: adminID(c), ProductID: lic.ProductID, IPAddress: c.ClientIP(),
		Changes: map[string]any{"email": lic.Email, "plan_id": lic.PlanID, "status": lic.Status, "key_hint": hint},
	})
	if h.Webhook != nil {
		// The licence can no longer be fetched, so the payload carries
		// what a receiver needs to match it.
		h.Webhook.Dispatch(c, lic.ProductID, model.EventLicenseDeleted, map[string]any{
			"license_id": id, "email": lic.Email, "product_id": lic.ProductID, "plan_id": lic.PlanID,
			"status": lic.Status, "external_customer_id": lic.ExternalCustomerID,
			"external_workspace_id": lic.ExternalWorkspaceID,
		})
	}
	response.NoContent(c)
}

// RefundLicense is the dashboard's "cancel and revoke": it cancels the
// licence's Stripe subscription and revokes the licence. It moves no
// money; a refund is made in Stripe, whose charge.refunded event then
// does the same to the licence. The route keeps its old name for the
// API clients that call it.
//
// POST /admin/licenses/:id/refund
func (h *AdminHandler) RefundLicense(c *gin.Context) {
	id := c.Param("id")
	lic, err := h.Store.FindLicenseByID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}
	if !requireKeyProductScope(c, lic.ProductID) {
		return
	}

	if lic.StripeSubscriptionID == "" {
		response.BadRequest(c, "license has no payment subscription to cancel")
		return
	}
	if h.CancelSubscription == nil {
		response.Err(c, http.StatusServiceUnavailable, "STRIPE_NOT_CONFIGURED",
			"Stripe is not configured on this install, so the subscription cannot be cancelled")
		return
	}
	// The subscription is cancelled before the licence changes: if
	// Stripe cannot confirm it, the customer may still be charged, and
	// revoking anyway would take the licence they are paying for.
	reverted, err := h.CancelSubscription(c, lic)
	if err != nil {
		var ae *apperr.AppError
		if errors.As(err, &ae) {
			response.Err(c, ae.Status, ae.Code, ae.Message)
			return
		}
		response.LogInternal(c, err)
		response.Err(c, http.StatusBadGateway, "STRIPE_UNAVAILABLE",
			"could not cancel the subscription in Stripe; nothing was changed, try again")
		return
	}
	// An upgraded licence goes back to the free plan it had before
	// paying, as a full refund in Stripe would leave it; the revert
	// has written its own audit line and plan.changed.
	if reverted {
		response.OK(c, gin.H{"status": "reverted_to_free_plan"})
		return
	}

	// Revoked only while the licence still carries the subscription just
	// cancelled, checked in the write itself. A subscription.deleted
	// handled since the read above may have put an upgraded licence back
	// on its free plan (the cancel then found no upgrade to revert), and
	// that free licence must not be revoked.
	lic.Status = model.StatusRevoked
	switch err := h.Store.UpdateLicenseFromSubscription(c, lic, "status"); {
	case errors.Is(err, store.ErrSubscriptionUnlinked):
		response.Conflict(c, "LICENSE_CHANGED",
			"the subscription is cancelled, but the license no longer belongs to it (it went back to its free plan or was unlinked meanwhile), so it was not revoked; reload it", nil)
		return
	case errors.Is(err, store.ErrLicenseRestricted):
		// Already revoked, by a click a moment earlier: nothing to add.
		response.OK(c, gin.H{"status": "refunded", "provider_result": "stripe_subscription_canceled"})
		return
	case err != nil:
		response.Internal(c, err)
		return
	}

	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "refunded",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"provider_result": "stripe_subscription_canceled"},
	})

	if h.Webhook != nil {
		h.Webhook.Dispatch(c, lic.ProductID, model.EventLicenseRevoked, map[string]any{
			"license_id": id, "email": lic.Email, "reason": "refund",
		})
	}

	response.OK(c, gin.H{"status": "refunded", "provider_result": "stripe_subscription_canceled"})
}

func (h *AdminHandler) SuspendLicense(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	if err := h.Store.SuspendLicense(c, id); err != nil {
		if errors.Is(err, store.ErrLicenseNotSuspendable) {
			response.Conflict(c, "LICENSE_NOT_SUSPENDABLE", err.Error(), nil)
			return
		}
		if errors.Is(err, store.ErrLicenseNotFound) {
			response.NotFound(c, err.Error())
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "suspended",
		ActorType: "admin", ActorID: adminID(c),
	})
	if lic, err := h.Store.FindLicenseByID(c, id); err == nil {
		if h.Webhook != nil {
			h.Webhook.Dispatch(c, lic.ProductID, "license.suspended", map[string]any{
				"license_id": id, "email": lic.Email,
			})
		}
		if h.Email != nil && lic.Email != "" {
			productName := ""
			if prod, perr := h.Store.FindProductByID(c, lic.ProductID); perr == nil {
				productName = prod.Name
			}
			h.Email.SendLicenseSuspended(lic.Email, productName, "")
		}
	}
	response.OK(c, gin.H{"status": "suspended"})
}

func (h *AdminHandler) ReinstateLicense(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	// A licence on a Stripe subscription goes back to the subscription
	// as Stripe has it now; read first, so a Stripe that cannot answer
	// leaves it suspended rather than usable on what it was before. A
	// licence that cannot be read is not reinstated either, as whether it
	// has a subscription is not known; one that does not exist is the
	// store's to refuse.
	var follow func(context.Context) error
	lic, err := h.Store.FindLicenseByID(c, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		response.Internal(c, err)
		return
	}
	if err == nil && lic.StripeSubscriptionID != "" && h.FollowSubscription != nil {
		if follow, err = h.FollowSubscription(c, lic); err != nil {
			var ae *apperr.AppError
			if errors.As(err, &ae) {
				response.Err(c, ae.Status, ae.Code, ae.Message)
				return
			}
			response.LogInternal(c, err)
			response.Err(c, http.StatusBadGateway, "STRIPE_UNAVAILABLE",
				"Stripe could not be reached to read this license's subscription; the license stays suspended — try again in a moment")
			return
		}
	}
	status, err := h.Store.ReinstateLicense(c, id)
	if errors.Is(err, store.ErrReinstateNeedsNewExpiry) {
		// A Stripe-billed licence takes no expiry date from here: it
		// ended with its subscription.
		msg := err.Error()
		if lic != nil && lic.StripeSubscriptionID != "" {
			msg = "this license's Stripe subscription has ended, so it cannot be reinstated: unlink it from Stripe to set an expiry date here, or the customer subscribes again"
		}
		response.Conflict(c, "EXPIRY_PASSED", msg, nil)
		return
	}
	if errors.Is(err, store.ErrLicenseNotReinstatable) {
		response.BadRequest(c, err.Error())
		return
	}
	if err != nil {
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "reinstated",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"status": status},
	})
	if lic, err := h.Store.FindLicenseByID(c, id); err == nil && h.Webhook != nil {
		h.Webhook.Dispatch(c, lic.ProductID, "license.reinstated", map[string]any{
			"license_id": id, "email": lic.Email, "status": status,
		})
	}
	// Then the subscription, which tells what it changes itself: a pause
	// Stripe made meanwhile, or the end of the subscription.
	followed := follow == nil
	if follow != nil {
		if err := follow(c); err != nil {
			slog.Warn("reinstate: subscription not applied to the license", "license_id", id, "error", err)
		} else {
			followed = true
		}
	}
	// usable only when it was looked at: not claimed for a licence that
	// could not be read back.
	out := gin.H{"status": status}
	if lic, err := h.Store.FindLicenseByID(c, id); err == nil {
		out["status"] = lic.Status
		out["usable"] = true
		// Reinstating lifts the suspension and nothing else: a licence
		// whose expiry and grace ran out while it was suspended goes on
		// as one that lapsed, and the next expiry check expires it (or
		// returns an upgraded one to its free plan); one on a Stripe
		// subscription is as the subscription is. The answer says
		// plainly when it does not work, and what brings it back.
		if !service.IsLicenseUsable(lic) {
			out["usable"] = false
			switch {
			case lic.StripeSubscriptionID == "":
				out["notice"] = "its expiry date passed while it was suspended, so it is not usable: set a new expiry date to keep it"
			case !followed:
				out["notice"] = "its Stripe subscription could not be applied to it, so it is not usable for now: the subscription's next change in Stripe sets it"
			case lic.Status == model.StatusSuspended:
				out["notice"] = "its Stripe subscription is paused, so it is not usable: it is again when the subscription resumes"
			case lic.Status == model.StatusCanceled:
				out["notice"] = "its Stripe subscription has ended, so it is not usable"
			default:
				out["notice"] = "its Stripe subscription is not paid up, so it is not usable: it is again when the subscription is paid"
			}
		}
	}
	response.OK(c, out)
}

// SetLicenseValidUntil sets or clears a license's expiry date. An
// empty valid_until makes the license perpetual. An expired license
// given a future (or no) expiry is usable again and takes back its
// plan's status: "trialing" on a trial plan, "active" otherwise.
// Suspended, revoked and canceled licenses keep their status — those
// are deliberate decisions, and only /reinstate undoes them.
func (h *AdminHandler) SetLicenseValidUntil(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	var req struct {
		ValidUntil string `json:"valid_until"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request body")
		return
	}

	lic, err := h.Store.FindLicenseByID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}

	// A subscription owns the expiry of the licence it bills: the next
	// renewal webhook overwrites whatever is set here, so accepting
	// the edit would look like it worked and then silently revert.
	// The dashboard hides the control; this closes the same door on
	// the API, which licenses:write API keys also reach.
	//
	// The link is what decides, not the payment provider. A one-time
	// Stripe purchase renews nothing and has no webhook that would
	// come back for the date, and a licence unlinked from a finished
	// subscription has nothing pointing at it at all — refusing those
	// would leave an expiry nobody on either side could set.
	if lic.StripeSubscriptionID != "" {
		response.Conflict(c, "STRIPE_MANAGED",
			"expiry for Stripe-billed licenses is managed by the subscription", nil)
		return
	}

	var validUntil *time.Time
	if req.ValidUntil != "" {
		ts, err := time.Parse(time.RFC3339, req.ValidUntil)
		if err != nil {
			response.BadRequest(c, "valid_until must be an RFC 3339 timestamp or empty")
			return
		}
		// Same rule as CreateLicense. Back-dating is not an "expire now"
		// shortcut: the grace-expiry sweep would pick the license up and
		// email the customer that it expired, so a mistyped year turns
		// into customer-facing mail. Use revoke/suspend to end a license.
		if !ts.After(time.Now()) {
			response.BadRequest(c, "valid_until must be in the future")
			return
		}
		validUntil = &ts
	}

	prevStatus, status, err := h.Store.SetLicenseValidUntil(c, id, validUntil)
	if err != nil {
		response.Internal(c, err)
		return
	}
	lic.ValidUntil, lic.Status = validUntil, status
	reactivated := status != prevStatus

	changes := map[string]any{"valid_until": req.ValidUntil}
	if reactivated {
		changes["status"] = map[string]any{"from": prevStatus, "to": status}
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "valid_until_changed",
		ActorType: "admin", ActorID: adminID(c),
		Changes: changes,
	})
	if h.Webhook != nil {
		// null valid_until means perpetual — send it explicitly so an
		// integration can tell "cleared" apart from "field omitted".
		payload := map[string]any{"license_id": id, "email": lic.Email, "valid_until": nil}
		if validUntil != nil {
			payload["valid_until"] = validUntil.Format(time.RFC3339)
		}
		h.Webhook.Dispatch(c, lic.ProductID, model.EventLicenseExpiryChanged, payload)
		// It received license.expired; tell it the licence is back.
		if reactivated {
			h.Webhook.Dispatch(c, lic.ProductID, "license.reinstated", map[string]any{
				"license_id": id, "email": lic.Email, "status": status,
			})
		}
	}
	model.FillLimits(lic)
	response.OK(c, lic)
}

// SetLicenseQuantity sets how many seats a license on a plan sold per
// seat holds, for one nothing bills: a sale made outside Stripe. A
// Stripe subscription's quantity is Stripe's, read back from it, so a
// value set here would be overwritten by the next event; it is refused
// instead, like the expiry of such a license.
//
// POST /admin/licenses/:id/quantity  { quantity }
func (h *AdminHandler) SetLicenseQuantity(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	var req struct {
		Quantity int `json:"quantity" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || req.Quantity < 1 || req.Quantity > model.MaxPlanQuantity {
		response.BadRequest(c, fmt.Sprintf("quantity must be between 1 and %d", model.MaxPlanQuantity))
		return
	}
	prev, err := h.Store.SetLicenseQuantity(c, id, req.Quantity)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		response.NotFound(c, "license not found")
		return
	case errors.Is(err, store.ErrQuantityStripeManaged):
		response.Conflict(c, "STRIPE_MANAGED", "seats for Stripe-billed licenses are managed by the subscription", nil)
		return
	case errors.Is(err, store.ErrQuantityNotPerSeat):
		response.Conflict(c, "NOT_PER_SEAT", "this license's plan is not sold per seat", nil)
		return
	}
	var outOfRange *store.QuantityRangeError
	var inUse *store.QuantityInUseError
	switch {
	case errors.As(err, &outOfRange):
		response.Conflict(c, "QUANTITY_OUT_OF_RANGE",
			fmt.Sprintf("this license's plan sells %d to %d seats", outOfRange.Min, outOfRange.Max),
			gin.H{"min": outOfRange.Min, "max": outOfRange.Max})
		return
	case errors.As(err, &inUse) && inUse.Code == "SEATS_IN_USE":
		response.Conflict(c, "SEATS_IN_USE",
			fmt.Sprintf("%d people are on or invited to this license; remove %d before going down to %d seats", inUse.InUse, inUse.InUse-inUse.Limit, inUse.Limit),
			gin.H{"in_use": inUse.InUse, "seat_limit": inUse.Limit})
		return
	case errors.As(err, &inUse):
		response.Conflict(c, "DEVICES_IN_USE",
			fmt.Sprintf("%d %s in use on this license; free %d before going down to %d", inUse.InUse, inUse.Kind, inUse.InUse-inUse.Limit, inUse.Limit),
			gin.H{"in_use": inUse.InUse, "activation_limit": inUse.Limit, "kind": inUse.Kind})
		return
	case err != nil:
		response.Internal(c, err)
		return
	}
	lic, err := h.Store.FindLicenseByIDWithCounts(c, id)
	if err != nil {
		response.Internal(c, err)
		return
	}
	if prev != req.Quantity {
		h.Store.Audit(c, &model.AuditLog{
			Entity: "license", EntityID: id, Action: "quantity_changed",
			ActorType: "admin", ActorID: adminID(c),
			Changes: map[string]any{"old_quantity": prev, "new_quantity": req.Quantity},
		})
		if h.Webhook != nil {
			h.Webhook.Dispatch(c, lic.ProductID, model.EventLicenseQuantityChanged, map[string]any{
				"license_id": id, "email": lic.Email, "plan_id": lic.PlanID,
				"old_quantity": prev, "new_quantity": req.Quantity,
			})
		}
	}
	model.FillLimits(lic)
	response.OK(c, lic)
}

// SetLicenseUpdatesUntil moves or clears the end of a license's
// maintenance period. Unlike valid_until this is not owned by Stripe:
// a paid renewal extends from whatever end is set here. Past dates
// are accepted — "no more updates as of last month" is a legitimate
// correction and has no side effect on the license itself.
//
// POST /admin/licenses/:id/updates-until  { updates_until: RFC 3339 | "" }
func (h *AdminHandler) SetLicenseUpdatesUntil(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	var req struct {
		UpdatesUntil string `json:"updates_until"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request body")
		return
	}
	lic, err := h.Store.FindLicenseByID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}
	// Only perpetual licenses have a period separate from valid_until.
	plan, err := h.Store.FindPlanByID(c, lic.PlanID)
	if err != nil {
		response.Internal(c, err)
		return
	}
	if plan.LicenseType != "perpetual" {
		response.Err(c, http.StatusBadRequest, "NOT_PERPETUAL",
			"only perpetual licenses have an update period; others follow valid_until")
		return
	}
	var updatesUntil *time.Time
	if req.UpdatesUntil != "" {
		ts, err := time.Parse(time.RFC3339, req.UpdatesUntil)
		if err != nil {
			response.BadRequest(c, "updates_until must be an RFC 3339 timestamp or empty")
			return
		}
		updatesUntil = &ts
	}
	// A finite cutoff is a maintenance feature like any other: a
	// replica on the previous version would ignore it, and a public
	// feed would serve past it.
	if updatesUntil != nil {
		if h.maintenanceGated(c) {
			return
		}
		prod, err := h.Store.FindProductByID(c, lic.ProductID)
		if err != nil {
			response.Internal(c, err)
			return
		}
		if h.feedNotGated(c, prod) {
			return
		}
	}
	// Granting updates for life ends the current period for good;
	// renewals bought for it are closed so a later refund cannot
	// take days off a period set afterwards. A finite edit keeps
	// the ledger: refunds then still remove what was paid for.
	// The write applies only if the period is still what was read
	// above: a renewal committing in between must not be overwritten.
	// A finite cutoff is written under the product's feed gating lock,
	// with the gating state re-read there: an ungate and re-gate
	// committing after the check above would restart the drain, and
	// the trigger on the write only sees that the gate is on.
	if h.beforeCutoffWrite != nil {
		h.beforeCutoffWrite()
	}
	applied, moved := false, false
	err = h.Store.RunInTx(c, func(ctx context.Context, tx bun.Tx) error {
		// Row first, then the gate: the order the triggers use.
		locked, err := store.LockLicenseIn(ctx, tx, lic.ID)
		if err != nil {
			return err
		}
		// The plan read above may have been changed underneath this
		// edit. A license moved off a perpetual plan has no period of
		// its own — and a plan change leaves the same NULL the admin
		// saw, so the compare-and-set below would not notice.
		lockedPlan, err := store.FindPlanByIDIn(ctx, tx, locked.PlanID)
		if err != nil {
			return err
		}
		if lockedPlan.LicenseType != "perpetual" || locked.ProductID != lic.ProductID {
			moved = true
			return nil
		}
		if updatesUntil != nil {
			if problem, err := h.maintenanceSwitchOff(ctx, tx); err != nil || problem != nil {
				return firstNonNil(err, problem)
			}
			problem, err := h.lockFeedGateIn(ctx, tx, locked.ProductID)
			if err != nil {
				return err
			}
			if problem != nil {
				return problem
			}
		}
		applied, err = store.SetLicenseUpdatesUntilIn(ctx, tx, lic.ID, lic.UpdatesUntil, updatesUntil, updatesUntil == nil)
		return err
	})
	if err != nil {
		if feedGateRefused(c, err) {
			return
		}
		if feedGateConflict(c, err) {
			return
		}
		response.Internal(c, err)
		return
	}
	if moved {
		response.Conflict(c, "LICENSE_CHANGED",
			"the license moved to another plan or product while you were editing it; reload and try again", nil)
		return
	}
	if !applied {
		response.Conflict(c, "LICENSE_CHANGED",
			"the license's update period changed while you were editing it; reload and try again", nil)
		return
	}
	lic.UpdatesUntil = updatesUntil
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "updates_until_changed",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"updates_until": req.UpdatesUntil},
	})
	if h.Webhook != nil {
		// null means updates for life, sent explicitly as for
		// license.expiry_changed.
		payload := map[string]any{"license_id": id, "email": lic.Email, "updates_until": nil, "reason": "admin"}
		if updatesUntil != nil {
			payload["updates_until"] = updatesUntil.Format(time.RFC3339)
		}
		h.Webhook.Dispatch(c, lic.ProductID, model.EventLicenseUpdatesChanged, payload)
	}
	model.FillLimits(lic)
	response.OK(c, lic)
}

// UnlinkStripeSubscription cuts a licence loose from a Stripe
// subscription that is over, so it can be managed locally again —
// moved to another plan, above all, which is refused while the link
// stands because nothing here can move the subscription itself.
//
// The check is Stripe's, not ours: no local state proves the billing
// stopped (suspend and revoke never reach Stripe, and "canceled" is
// also what an `unpaid` subscription reads as, which paying the
// invoice revives). SubscriptionEnded asks Stripe and is wired in
// main; without it there is nothing to confirm with and the endpoint
// refuses.
//
// Afterwards a refund of that subscription's last invoice no longer
// finds the licence by subscription id — it falls back to the payment
// intent and the customer — which is why this is a deliberate action
// and not something inferred from a webhook.
//
// POST /admin/licenses/:id/stripe/unlink
func (h *AdminHandler) UnlinkStripeSubscription(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	lic, err := h.Store.FindLicenseByID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}
	if lic.StripeSubscriptionID == "" {
		response.OK(c, gin.H{"status": "not_linked"})
		return
	}
	if h.SubscriptionEnded == nil {
		// Its own code, not STRIPE_UNAVAILABLE. Both answers mean
		// "Stripe cannot tell us", but only one of them is worth
		// retrying: an install without Stripe keys will answer this
		// way forever, while a failed call may well succeed next time.
		// A client that sees one code for both cannot decide.
		// Same naming as EMAIL_NOT_CONFIGURED / SIGNING_NOT_CONFIGURED.
		response.Err(c, http.StatusServiceUnavailable, "STRIPE_NOT_CONFIGURED",
			"Stripe is not configured on this install, so the subscription's state cannot be confirmed")
		return
	}
	ended, err := h.SubscriptionEnded(c, lic.StripeSubscriptionID)
	if err != nil {
		// Stripe's own refusals carry their own wording — a key that
		// cannot see the subscription is a different problem from a
		// call that failed.
		var ae *apperr.AppError
		if errors.As(err, &ae) {
			response.Err(c, ae.Status, ae.Code, ae.Message)
			return
		}
		response.Err(c, http.StatusBadGateway, "STRIPE_UNAVAILABLE",
			"could not ask Stripe about this subscription; try again")
		return
	}
	if !ended {
		response.Conflict(c, "SUBSCRIPTION_LIVE",
			"Stripe still has this subscription; cancel it there (or from the customer portal) before unlinking", nil)
		return
	}
	subscriptionID := lic.StripeSubscriptionID
	// Cleared only while the licence still points at the subscription
	// Stripe just answered about. A checkout that linked a new one in
	// the meantime is not what the admin confirmed, and unlinking it
	// would cut a subscription that is still billing.
	cleared, err := h.Store.ClearStripeSubscription(c, id, subscriptionID)
	if err != nil {
		response.Internal(c, err)
		return
	}
	if !cleared {
		response.Conflict(c, "SUBSCRIPTION_CHANGED",
			"this license moved to a different Stripe subscription while you were looking at it; reload and check again", nil)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "stripe_unlinked",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"stripe_subscription_id": subscriptionID},
	})
	response.OK(c, gin.H{"status": "unlinked"})
}

func (h *AdminHandler) DeleteActivation(c *gin.Context) {
	id := c.Param("id")
	pid, err := h.Store.GetActivationProductID(c, id)
	if err != nil {
		response.NotFound(c, "activation not found")
		return
	}
	if !requireKeyProductScope(c, pid) {
		return
	}
	act, err := h.Store.FindActivationByID(c, id)
	if err != nil {
		response.NotFound(c, "activation not found")
		return
	}
	if err := h.Store.DeleteActivationByID(c, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			// Removed meanwhile by another call, which reports it.
			response.NotFound(c, "activation not found")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "activation", EntityID: id, Action: "deleted",
		ActorType: "admin", ActorID: adminID(c), ProductID: pid,
		Changes: map[string]any{"license_id": act.LicenseID, "identifier": act.Identifier},
	})
	if h.Webhook != nil {
		h.Webhook.Dispatch(c, pid, "license.deactivated", map[string]any{
			"license_id": act.LicenseID, "identifier": act.Identifier,
		})
	}
	response.NoContent(c)
}

// ─── Audit Logs ───

func (h *AdminHandler) ListAuditLogs(c *gin.Context) {
	page := listPage(c)
	logs, total, err := h.Store.ListAuditLogs(c,
		c.Query("entity"), c.Query("entity_id"), c.Query("product_id"),
		page.Offset, page.Limit)
	if err != nil {
		response.Internal(c, err)
		return
	}
	listOK(c, "audit_logs", logs, total, page)
}

// ─── Users ───

func (h *AdminHandler) ListUsers(c *gin.Context) {
	page := listPage(c)
	users, total, err := h.Store.ListUsers(c, c.Query("search"), page.Offset, page.Limit)
	if err != nil {
		response.Internal(c, err)
		return
	}
	listOK(c, "users", users, total, page)
}

// ─── Helpers ───

func adminID(c *gin.Context) string {
	v, _ := c.Get("user_id")
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func queryInt(c *gin.Context, key string, def int) int {
	if v := c.Query(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// checkLicenseScope is the per-handler entry point for API-key
// product scoping on license-id-bearing routes. Looks up the
// license's product_id and defers to requireKeyProductScope. Returns
// true on pass (caller continues); false after writing a 404 or 403
// (caller must `return`).
func (h *AdminHandler) checkLicenseScope(c *gin.Context, licenseID string) bool {
	pid, err := h.Store.GetLicenseProductID(c, licenseID)
	if err != nil {
		// sql.ErrNoRows is the dominant failure here; surface as 404.
		// Other DB errors are rare enough that 404 is still a safe
		// answer — we'd hit them again in the real handler.
		response.NotFound(c, "license not found")
		return false
	}
	return requireKeyProductScope(c, pid)
}

// requireKeyProductScope blocks an API key bound to product A from
// touching resources that belong to product B. Returns true to
// continue, false after writing a 403 (caller should `return`).
//
//   - session auth → true (admin dashboards span all products)
//   - api_key with empty product_id → true (system-wide key)
//   - api_key with matching product_id → true
//   - api_key with different product_id → 403 + false
//
// Call AFTER resolving the resource's product_id. Two-hop lookups
// (e.g. seat → license → product) just pass the final product_id
// here; this helper doesn't try to be clever.
func requireKeyProductScope(c *gin.Context, resourceProductID string) bool {
	v, ok := c.Get("api_key")
	if !ok {
		return true
	}
	ak, ok := v.(*model.APIKey)
	if !ok || ak == nil || ak.ProductID == "" {
		return true
	}
	if ak.ProductID == resourceProductID {
		return true
	}
	response.Err(c, http.StatusForbidden, "PRODUCT_SCOPE_MISMATCH",
		"api_key is bound to a different product")
	return false
}

// keyProductFilter narrows a list's product_id filter for an API key
// bound to a product: the filter becomes the key's product, and asking
// for another product is a 403. Every list or export that can return
// another product's rows goes through here, so a bound key never sees
// them even when it leaves the filter out. Returns false after writing
// the 403 (caller should `return`).
func keyProductFilter(c *gin.Context, productID string) (string, bool) {
	v, ok := c.Get("api_key")
	if !ok {
		return productID, true
	}
	ak, ok := v.(*model.APIKey)
	if !ok || ak == nil || ak.ProductID == "" {
		return productID, true
	}
	if productID != "" && productID != ak.ProductID {
		response.Err(c, http.StatusForbidden, "PRODUCT_SCOPE_MISMATCH",
			"api_key is bound to a different product")
		return "", false
	}
	return ak.ProductID, true
}

// ─── Usage (admin) ───

func (h *AdminHandler) ListLicenseUsage(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	page := listPage(c)
	events, total, err := h.Store.ListUsageEvents(c, id, c.Query("feature"), page.Offset, page.Limit)
	if err != nil {
		response.Internal(c, err)
		return
	}
	counters, _ := h.Store.GetUsageSummary(c, id)
	listOK(c, "events", events, total, page, gin.H{"counters": response.Array(counters)})
}

func (h *AdminHandler) ResetLicenseUsage(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	var req struct {
		Feature   string `json:"feature" binding:"required"`
		Period    string `json:"period"`
		PeriodKey string `json:"period_key"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "feature is required")
		return
	}
	period := req.Period
	if period == "" {
		period = "monthly"
	}
	// A period no counter is kept for would reset nothing and say so.
	if !quotaPeriods[period] {
		response.BadRequest(c, "period must be hourly, daily, monthly or yearly")
		return
	}
	periodKey := req.PeriodKey
	if periodKey == "" {
		periodKey = store.CurrentPeriodKey(period)
	}
	if err := h.Store.ResetUsageCounter(c, id, req.Feature, period, periodKey); err != nil {
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "usage_reset",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"feature": req.Feature, "period": period, "period_key": periodKey},
	})
	response.OK(c, gin.H{"status": "reset"})
}

// ─── Analytics (admin) ───

func (h *AdminHandler) ListAnalytics(c *gin.Context) {
	productID := c.Query("product_id")
	granularity := c.Query("granularity")
	var from, to time.Time
	if v := c.Query("from"); v != "" {
		from, _ = parseDay(v)
	}
	if v := c.Query("to"); v != "" {
		to, _ = parseDay(v)
	}
	if from.IsZero() {
		from = time.Now().AddDate(0, -1, 0)
	}
	if to.IsZero() {
		to = time.Now()
	}

	// Analytics is the one list that is not paged. It is a time
	// series: the caller already bounds it by asking for a date range,
	// every row is one day (or week, or month) of it, and the chart
	// that reads it draws the whole window — handing it page 2 of a
	// line would draw a line with a hole in it.
	if granularity == "weekly" || granularity == "monthly" {
		snapshots, err := h.Store.ListAnalyticsSnapshotsAggregated(c, productID, from, to, granularity)
		if err != nil {
			response.Internal(c, err)
			return
		}
		response.OK(c, gin.H{"snapshots": response.Array(snapshots), "granularity": granularity})
		return
	}

	snapshots, err := h.Store.ListAnalyticsSnapshots(c, productID, from, to)
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, gin.H{"snapshots": response.Array(snapshots)})
}

func analyticsFilter(c *gin.Context) store.AnalyticsFilter {
	f := store.AnalyticsFilter{
		ProductID:   c.Query("product_id"),
		PlanID:      c.Query("plan_id"),
		LicenseType: c.Query("license_type"),
		Status:      c.Query("status"),
	}
	if v := c.Query("from"); v != "" {
		f.From, _ = parseDay(v)
	}
	if v := c.Query("to"); v != "" {
		if t, ok := endOfDay(v); ok {
			f.To = t
		}
	}
	return f
}

// endOfDay parses a "to" date (YYYY-MM-DD) as the last instant of that
// day, so a `created_at <= to` filter includes the whole date rather
// than stopping at its midnight. The last instant is stated to the
// microsecond, the precision bun writes times at and Postgres keeps, so
// the bound compared is exactly this value.
func endOfDay(v string) (time.Time, bool) {
	t, ok := parseDay(v)
	if !ok {
		return time.Time{}, false
	}
	return t.Add(24*time.Hour - time.Microsecond), true
}

// parseDay parses a YYYY-MM-DD date for the analytics filters, which
// ignore one that does not parse. Years 1 to 9999 only: Go takes year 0,
// Postgres has none, and a query given it failed as an internal error.
func parseDay(v string) (time.Time, bool) {
	t, err := time.Parse("2006-01-02", v)
	if err != nil || t.Year() < 1 {
		return time.Time{}, false
	}
	return t, true
}

func (h *AdminHandler) AnalyticsSummary(c *gin.Context) {
	summary, err := h.Store.GetAnalyticsSummary(c, analyticsFilter(c))
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, summary)
}

func (h *AdminHandler) AnalyticsBreakdown(c *gin.Context) {
	dimension := c.Query("dimension")
	if dimension != "status" && dimension != "plan" && dimension != "license_type" {
		response.BadRequest(c, "dimension must be status, plan, or license_type")
		return
	}
	items, err := h.Store.GetLicenseBreakdown(c, analyticsFilter(c), dimension)
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, gin.H{"items": response.Array(items)})
}

func (h *AdminHandler) AnalyticsUsageTop(c *gin.Context) {
	productID := c.Query("product_id")
	var from, to time.Time
	if v := c.Query("from"); v != "" {
		from, _ = parseDay(v)
	}
	if v := c.Query("to"); v != "" {
		// Usage is compared by timestamp: a midnight bound would drop the
		// whole "to" day, usually today.
		to, _ = endOfDay(v)
	}
	limit := queryInt(c, "limit", 10)
	features, err := h.Store.GetTopFeatureUsage(c, productID, from, to, limit)
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, gin.H{"features": response.Array(features)})
}

func (h *AdminHandler) AnalyticsActivationTrend(c *gin.Context) {
	productID := c.Query("product_id")
	var from, to time.Time
	if v := c.Query("from"); v != "" {
		from, _ = parseDay(v)
	}
	if v := c.Query("to"); v != "" {
		// A midnight bound would drop every activation made on the "to"
		// day, which is usually today.
		to, _ = endOfDay(v)
	}
	trend, err := h.Store.GetActivationTrend(c, productID, from, to)
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, gin.H{"trend": response.Array(trend)})
}

func (h *AdminHandler) AnalyticsInsights(c *gin.Context) {
	f := analyticsFilter(c)
	growth, err := h.Store.GetGrowthMetrics(c, f.ProductID)
	if err != nil {
		response.Internal(c, err)
		return
	}
	ageDist, _ := h.Store.GetLicenseAgeDistribution(c, f.ProductID)
	topUsers, _ := h.Store.GetTopUsers(c, f.ProductID, queryInt(c, "top_limit", 10))
	retention, _ := h.Store.GetRetentionData(c, f.ProductID, queryInt(c, "months", 6))
	recentActivity, _ := h.Store.GetRecentActivity(c, f.ProductID, queryInt(c, "activity_limit", 20))

	response.OK(c, gin.H{
		"growth":           growth,
		"age_distribution": response.Array(ageDist),
		"top_users":        response.Array(topUsers),
		"retention":        response.Array(retention),
		"recent_activity":  response.Array(recentActivity),
	})
}

func (h *AdminHandler) GetUserDetail(c *gin.Context) {
	id := c.Param("id")
	detail, err := h.Store.GetUserDetail(c, id)
	if err != nil {
		response.NotFound(c, "user not found")
		return
	}
	// Same rule as the licenses list: the customer view shows which
	// license is which, not the credential itself. The detail keeps
	// its existing shape and the hints ride alongside it.
	hints, prefixes := h.licenseKeyHints(detail.Licenses)
	model.FillLimits(detail.Licenses...)
	// A membership shows the member's own key, the one they use, by the
	// same hint.
	memberHints, memberPrefixes := make(map[string]string), make(map[string]string)
	for _, seat := range detail.Memberships {
		if prefix, hint := keyHint(h.Store.DecryptMemberKey(seat)); hint != "" {
			memberHints[seat.ID], memberPrefixes[seat.ID] = hint, prefix
		}
	}
	response.OK(c, struct {
		*store.UserDetail
		LicenseKeyHints    map[string]string `json:"license_key_hints"`
		LicenseKeyPrefixes map[string]string `json:"license_key_prefixes"`
		MemberKeyHints     map[string]string `json:"member_key_hints"`
		MemberKeyPrefixes  map[string]string `json:"member_key_prefixes"`
	}{UserDetail: detail, LicenseKeyHints: hints, LicenseKeyPrefixes: prefixes,
		MemberKeyHints: memberHints, MemberKeyPrefixes: memberPrefixes})
}

// ─── Addons ───

func (h *AdminHandler) ListAddons(c *gin.Context) {
	page := listPage(c)
	addons, total, err := h.Store.ListAddons(c, c.Query("product_id"), c.Query("search"), page)
	if err != nil {
		response.Internal(c, err)
		return
	}
	listOK(c, "addons", addons, total, page)
}

func (h *AdminHandler) CreateAddon(c *gin.Context) {
	var req struct {
		ProductID   string `json:"product_id" binding:"required"`
		Name        string `json:"name" binding:"required"`
		Slug        string `json:"slug" binding:"required"`
		Description string `json:"description"`
		Feature     string `json:"feature" binding:"required"`
		ValueType   string `json:"value_type" binding:"required"`
		Value       string `json:"value" binding:"required"`
		QuotaPeriod string `json:"quota_period"`
		QuotaUnit   string `json:"quota_unit"`
		SortOrder   int    `json:"sort_order"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "product_id, name, slug, feature, value_type, and value are required")
		return
	}
	if err := apperr.ValidateName("name", req.Name); err != nil {
		response.BadRequest(c, err.Message)
		return
	}
	if err := apperr.ValidateSlug(req.Slug); err != nil {
		response.BadRequest(c, err.Message)
		return
	}
	switch req.ValueType {
	case "bool", "int", "string", "quota":
	default:
		response.BadRequest(c, "value_type must be bool, int, string, or quota")
		return
	}
	value, period, verr := normalizeFeatureValue(req.ValueType, req.Value, req.QuotaPeriod)
	if verr != nil {
		response.BadRequest(c, verr.Error())
		return
	}
	req.Value, req.QuotaPeriod = value, period
	if req.Feature = strings.TrimSpace(req.Feature); req.Feature == "" {
		response.BadRequest(c, "feature is required")
		return
	}

	a := &model.Addon{
		ProductID: req.ProductID, Name: req.Name, Slug: req.Slug,
		Description: req.Description, Feature: req.Feature,
		ValueType: req.ValueType, Value: req.Value,
		QuotaPeriod: req.QuotaPeriod, QuotaUnit: req.QuotaUnit,
		Active: true, SortOrder: req.SortOrder,
	}
	if err := h.Store.CreateAddon(c, a); err != nil {
		// The insert fails for two quite different reasons and the
		// admin has to be able to tell them apart.
		switch {
		case store.IsForeignKeyViolation(err):
			response.NotFound(c, "product not found")
		case store.IsUniqueViolation(err):
			response.Err(c, http.StatusConflict, "DUPLICATE", "addon slug already exists for this product")
		default:
			response.Internal(c, err)
		}
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "addon", EntityID: a.ID, Action: "created",
		ActorType: "admin", ActorID: adminID(c),
	})
	response.Created(c, a)
}

func (h *AdminHandler) UpdateAddon(c *gin.Context) {
	a, err := h.Store.FindAddonByID(c, c.Param("id"))
	if err != nil {
		response.NotFound(c, "addon not found")
		return
	}

	var req struct {
		Name *string `json:"name"`
		// The slug is an addon's handle in the admin UI and nothing
		// reads it beyond the per-product unique index, so a typo is
		// worth being able to fix — as it already is on a plan.
		Slug        *string `json:"slug"`
		Description *string `json:"description"`
		Feature     *string `json:"feature"`
		ValueType   *string `json:"value_type"`
		Value       *string `json:"value"`
		QuotaPeriod *string `json:"quota_period"`
		QuotaUnit   *string `json:"quota_unit"`
		Active      *bool   `json:"active"`
		SortOrder   *int    `json:"sort_order"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request")
		return
	}
	if req.Name != nil {
		a.Name = *req.Name
	}
	if req.Slug != nil {
		a.Slug = *req.Slug
	}
	if req.Description != nil {
		a.Description = *req.Description
	}
	if req.Feature != nil {
		a.Feature = *req.Feature
	}
	if req.ValueType != nil {
		a.ValueType = *req.ValueType
	}
	if req.Value != nil {
		a.Value = *req.Value
	}
	if req.QuotaPeriod != nil {
		a.QuotaPeriod = *req.QuotaPeriod
	}
	if req.QuotaUnit != nil {
		a.QuotaUnit = *req.QuotaUnit
	}
	if req.Active != nil {
		a.Active = *req.Active
	}
	if req.SortOrder != nil {
		a.SortOrder = *req.SortOrder
	}
	// The create path checks all of this; an update went straight to
	// the database, so a name, a type or a value refused at creation
	// could be put on the same addon a moment later.
	if req.Name != nil {
		if err := apperr.ValidateName("name", a.Name); err != nil {
			response.BadRequest(c, err.Message)
			return
		}
	}
	if req.Slug != nil {
		if err := apperr.ValidateSlug(a.Slug); err != nil {
			response.BadRequest(c, err.Message)
			return
		}
	}
	switch a.ValueType {
	case "bool", "int", "string", "quota":
	default:
		response.BadRequest(c, "value_type must be bool, int, string, or quota")
		return
	}
	if strings.TrimSpace(a.Feature) == "" {
		response.BadRequest(c, "feature is required")
		return
	}
	a.Feature = strings.TrimSpace(a.Feature)
	value, period, verr := normalizeFeatureValue(a.ValueType, a.Value, a.QuotaPeriod)
	if verr != nil {
		response.BadRequest(c, verr.Error())
		return
	}
	a.Value, a.QuotaPeriod = value, period
	if err := h.Store.UpdateAddon(c, a); err != nil {
		if store.IsUniqueViolation(err) {
			response.Err(c, http.StatusConflict, "DUPLICATE", "addon slug already exists for this product")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "addon", EntityID: a.ID, Action: "updated",
		ActorType: "admin", ActorID: adminID(c),
	})
	response.OK(c, a)
}

func (h *AdminHandler) DeleteAddon(c *gin.Context) {
	pid := h.Store.ProductOfAudited(c, "addon", c.Param("id")) // gone after the delete
	if err := h.Store.DeleteAddon(c, c.Param("id")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			response.NotFound(c, "addon not found")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "addon", EntityID: c.Param("id"), Action: "deleted",
		ActorType: "admin", ActorID: adminID(c), ProductID: pid,
	})
	response.NoContent(c)
}

func (h *AdminHandler) AddLicenseAddon(c *gin.Context) {
	id := c.Param("id")
	productID, err := h.Store.GetLicenseProductID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}
	if !requireKeyProductScope(c, productID) {
		return
	}
	var req struct {
		AddonID string `json:"addon_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "addon_id is required")
		return
	}
	addon, err := h.Store.FindAddonByID(c, req.AddonID)
	if errors.Is(err, sql.ErrNoRows) {
		response.NotFound(c, "addon not found")
		return
	}
	if err != nil {
		response.Internal(c, err)
		return
	}
	// An addon grants its feature to the licences of its own product.
	// Attached to another product's licence, that feature would show
	// up in the licence's entitlements and token all the same.
	if addon.ProductID != productID {
		response.Err(c, http.StatusBadRequest, "ADDON_PRODUCT_MISMATCH",
			"addon does not belong to the license's product")
		return
	}
	la := &model.LicenseAddon{LicenseID: id, AddonID: req.AddonID, Enabled: true}
	created, err := h.Store.AddLicenseAddon(c, la)
	if err != nil {
		if errors.Is(err, store.ErrAddonInactive) {
			response.Err(c, http.StatusConflict, "ADDON_INACTIVE",
				"this addon is no longer offered; licenses that have it keep it")
			return
		}
		if errors.Is(err, sql.ErrNoRows) || store.IsForeignKeyViolation(err) {
			// The addon or the licence was deleted meanwhile.
			response.NotFound(c, "addon not found")
			return
		}
		response.Internal(c, err)
		return
	}
	if !created {
		// Already attached: answer with the attachment that exists.
		response.OK(c, la)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "addon_added",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"addon_id": req.AddonID},
	})
	response.Created(c, la)
}

func (h *AdminHandler) RemoveLicenseAddon(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	if err := h.Store.RemoveLicenseAddon(c, id, c.Param("addon_id")); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			response.NotFound(c, "addon is not attached to this license")
			return
		}
		response.Internal(c, err)
		return
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "addon_removed",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"addon_id": c.Param("addon_id")},
	})
	response.NoContent(c)
}

func (h *AdminHandler) ListLicenseAddons(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	page := listPage(c)
	addons, total, err := h.Store.ListLicenseAddons(c, id, page)
	if err != nil {
		response.Internal(c, err)
		return
	}
	listOK(c, "addons", addons, total, page)
}

func (h *AdminHandler) ListFloatingSessions(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	page := listPage(c)
	sessions, total, err := h.Store.ListFloatingSessions(c, id, page)
	if err != nil {
		response.Internal(c, err)
		return
	}
	active, _ := h.Store.CountActiveFloating(c, id)
	listOK(c, "sessions", sessions, total, page, gin.H{"active": active})
}

// ─── Change Plan (admin) ───

// seatsInUseError refuses a change of plan that seats fewer people than
// the licence has.
type seatsInUseError struct{ inUse, limit int }

func (e *seatsInUseError) Error() string { return "SEATS_IN_USE" }

func (h *AdminHandler) ChangeLicensePlan(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		PlanID string `json:"plan_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "plan_id is required")
		return
	}

	l, err := h.Store.FindLicenseByID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}
	if !requireKeyProductScope(c, l.ProductID) {
		return
	}

	plan, err := h.Store.FindPlanByID(c, req.PlanID)
	if err != nil {
		response.NotFound(c, "plan not found")
		return
	}
	if plan.ProductID != l.ProductID {
		response.BadRequest(c, "plan must belong to the same product")
		return
	}

	oldPlanID := l.PlanID
	oldPlan, err := h.Store.FindPlanByID(c, oldPlanID)
	if err != nil {
		response.Internal(c, err)
		return
	}
	l.PlanID = req.PlanID
	// An early refusal with the usual message: the switch is read
	// again inside the transaction, where the plan that decides
	// whether a period is granted at all is the locked one.
	if plan.LicenseType == "perpetual" && oldPlan.LicenseType != "perpetual" &&
		plan.InitialUpdatesUntil(time.Now()) != nil && h.maintenanceGated(c) {
		return
	}
	// What happens to the update period follows the license types,
	// and both plans are read again under lock inside the write: a
	// plan retyped between this handler's read and its write would
	// otherwise decide the license's shape by a stale reading — most
	// of all when the target has just become perpetual, where the
	// stale branch would clear a paid period and close its renewal
	// ledger.
	moved := false
	// What the re-shape decided, for the audit entry: support reads
	// that log to answer "why is this licence active now" and "who
	// moved its expiry date".
	newStatus, newValidUntil := "", ""
	// Seats carried to a plan sold per seat, when they changed: they set
	// both the people and the devices the licence holds.
	oldQuantity, newQuantity := 0, 0
	if h.beforeCutoffWrite != nil {
		h.beforeCutoffWrite()
	}
	err = h.Store.RunInTx(c, func(ctx context.Context, tx bun.Tx) error {
		// Rows first, then the gate: the license being written, and
		// the plan it moves to, whose key this write references.
		locked, err := store.LockLicenseIn(ctx, tx, l.ID)
		if err != nil {
			return err
		}
		if err := store.LockReferencedRowsIn(ctx, tx, req.PlanID, ""); err != nil {
			return err
		}
		if locked.PlanID != oldPlanID {
			moved = true
			return nil
		}
		newPlan, err := store.FindPlanByIDIn(ctx, tx, req.PlanID)
		if err != nil {
			return err
		}
		fromPlan, err := store.FindPlanByIDIn(ctx, tx, locked.PlanID)
		if err != nil {
			return err
		}
		if newPlan.ProductID != locked.ProductID {
			moved = true
			return nil
		}
		// Asked to "move" to the plan it is on: nothing changes, not even
		// the shape the plan's type would give a licence issued now. The
		// plan may have been retyped since this licence was issued, and
		// a write here would quietly clear its update period.
		if newPlan.ID == locked.PlanID {
			return nil
		}

		// While a licence is tied to a Stripe subscription, its plan
		// is Stripe's to change, not this endpoint's: nothing here
		// moves the subscription, so Stripe would keep charging the
		// old price while the admin panel, the portal and the
		// subscription row all showed the new plan, until the next
		// subscription event put the plan of the price Stripe bills
		// back. The portal's change-plan does it in the right order,
		// Stripe first, and a price moved in Stripe itself reaches the
		// licence through that sync. A plan's Stripe price is unique,
		// so there is no same-price move to wave through either.
		//
		// No local state is taken as proof that the billing ended:
		// suspending and revoking never reach Stripe at all, and even
		// "canceled" is what Stripe's `unpaid` is written as, which
		// an invoice paid later revives. The way out is
		// UnlinkStripeSubscription — a deliberate act with Stripe's
		// own answer behind it.
		if locked.StripeSubscriptionID != "" && newPlan.ID != locked.PlanID {
			return errStripeBilledPlanChange
		}
		// A keyless trial stays on a standard plan: its app has no key to
		// check out a floating one with.
		if locked.KeylessTrial() && newPlan.LicenseModel == "floating" {
			return store.ErrPlanHasKeylessTrials
		}

		// Nobody is removed by a change of plan, as in the portal's
		// downgrade: with more people on or invited to the licence than
		// the new plan seats, the room is freed first, rather than the
		// members who joined last finding themselves paused. One that
		// leaves a licence over a limit it was already over, but no
		// further, goes ahead. A plan sold per seat takes the seats the
		// licence holds: its people, within what the plan sells. Asked to
		// "move" to the plan it is on, nothing changes: its seats are set
		// where they are set, through Stripe or the quantity control.
		used, err := store.CountInUseIn(ctx, tx, l.ID)
		if err != nil {
			return err
		}
		l.Quantity = locked.Quantity
		if newPlan.PerSeat && newPlan.ID != locked.PlanID {
			qty := locked.Quantity
			if !fromPlan.PerSeat {
				qty = used.People
			}
			qty = max(qty, newPlan.MinQuantity, 1)
			if newPlan.MaxQuantity > 0 {
				qty = min(qty, newPlan.MaxQuantity)
			}
			l.Quantity = qty
		}
		oldSeats, _ := fromPlan.Limits(locked.Quantity)
		newSeats, _ := newPlan.Limits(l.Quantity)
		if newSeats > 0 && used.People > newSeats && (oldSeats == 0 || newSeats < oldSeats) {
			return &seatsInUseError{inUse: used.People, limit: newSeats}
		}

		// The maintenance period follows the license type. Leaving
		// perpetual clears it (subscriptions follow valid_until);
		// entering perpetual starts the new plan's period; moving
		// between perpetual plans keeps what the customer already
		// has, and is not written at all — a renewal may have
		// committed since this handler read the license, and writing
		// the old value back would take that paid time away. A change
		// of license type starts a new period, and the renewal ledger
		// of the old one is closed with it.
		update := store.UpdateLicenseIn
		cols := []string{"plan_id"}
		if l.Quantity != locked.Quantity {
			cols = append(cols, "quantity")
			oldQuantity, newQuantity = locked.Quantity, l.Quantity
		}
		grantsPeriod := false
		switch {
		case newPlan.LicenseType != "perpetual":
			l.UpdatesUntil = nil
			cols = append(cols, "updates_until")
			update = store.UpdateLicenseAndSupersedeRenewalsIn
		case fromPlan.LicenseType != "perpetual":
			updates := newPlan.InitialUpdatesUntil(time.Now())
			l.UpdatesUntil = updates
			grantsPeriod = updates != nil
			cols = append(cols, "updates_until")
			update = store.UpdateLicenseAndSupersedeRenewalsIn
		default:
			l.UpdatesUntil = locked.UpdatesUntil
		}
		// A licence takes the shape the new plan would have issued it
		// in. Without this it keeps the old type's: a trial licence
		// moved to a perpetual plan stays "trialing" with the trial's
		// valid_until, so the customer who just bought it is refused
		// on the day the trial would have ended — and the hourly
		// trial sweep marks it expired. Only the status a plan change
		// can speak for is touched: suspended and revoked are
		// somebody's decision about this licence, not about its plan.
		if fromPlan.LicenseType != newPlan.LicenseType {
			status := locked.Status
			if newPlan.LicenseType == "trial" {
				if status == model.StatusActive || status == model.StatusTrialing {
					status = model.StatusTrialing
				}
			} else if status == model.StatusTrialing {
				// Only the trial's own status is this endpoint's to
				// settle: "trialing" describes the plan the licence
				// was on, and nothing else can clear it (reinstate
				// takes suspended, expired and canceled — not this).
				// An expired licence is left expired: moving a plan
				// is not evidence that anyone paid, and giving access
				// back has its own deliberate action.
				status = model.StatusActive
			}
			if status != locked.Status {
				l.Status = status
				newStatus = status
				cols = append(cols, "status")
			}
			// The deadline moves only when a trial is on one side of
			// the change, because only then is it the plan's: a trial
			// plan issues one, and it leaves with the trial. Between
			// two plans that issue none — perpetual to subscription,
			// say — whatever date the licence carries is an admin's
			// own, set through the expiry control and shown in the
			// dashboard, and clearing it here would hand the customer
			// a licence that never expires without saying so.
			if fromPlan.LicenseType == "trial" || newPlan.LicenseType == "trial" {
				var until *time.Time
				if newPlan.LicenseType == "trial" && newPlan.TrialDays > 0 {
					t := time.Now().Add(time.Duration(newPlan.TrialDays) * 24 * time.Hour)
					until = &t
				}
				if !model.SameEnd(until, locked.ValidUntil) {
					l.ValidUntil = until
					cols = append(cols, "valid_until")
					newValidUntil = "cleared"
					if until != nil {
						newValidUntil = until.Format(time.RFC3339)
					}
				}
			}
		}

		if grantsPeriod {
			// Granting a period here is an issuance like any other:
			// every replica must understand it, the product's feeds
			// must require the key, and what the public feed handed
			// out before the gate went up must have expired.
			if problem, err := h.maintenanceSwitchOff(ctx, tx); err != nil || problem != nil {
				return firstNonNil(err, problem)
			}
			problem, err := h.lockFeedGateIn(ctx, tx, locked.ProductID)
			if err != nil {
				return err
			}
			if problem != nil {
				return problem
			}
		}
		if err := update(ctx, tx, l, cols...); err != nil {
			return err
		}
		// The subscription row is part of the licence's shape, not a
		// separate record to drift from it: issuance writes one for
		// trial and subscription plans, and nothing downstream would
		// correct it — the hourly sync only repairs expired, canceled
		// and revoked, so a licence that left a trial would read
		// "active" here and "trialing" there for good.
		effectiveStatus := locked.Status
		if newStatus != "" {
			effectiveStatus = newStatus
		}
		// The deadline the licence actually carries after this write:
		// the re-shape above sets it only when the plan's type
		// changed, and the subscription's trial window is derived
		// from it rather than reckoned again.
		effectiveUntil := locked.ValidUntil
		if slices.Contains(cols, "valid_until") {
			effectiveUntil = l.ValidUntil
		}
		return store.SyncLicenseSubscriptionIn(ctx, tx, l.ID, newPlan, effectiveStatus, effectiveUntil)
	})
	if err != nil {
		var seats *seatsInUseError
		if errors.As(err, &seats) {
			response.Conflict(c, "SEATS_IN_USE",
				fmt.Sprintf("%d people are on or invited to this license; remove %d before moving it to a plan with %d seats", seats.inUse, seats.inUse-seats.limit, seats.limit),
				gin.H{"in_use": seats.inUse, "seat_limit": seats.limit})
			return
		}
		if errors.Is(err, store.ErrPlanHasKeylessTrials) {
			response.Err(c, http.StatusConflict, "KEYLESS_TRIAL",
				"a keyless trial cannot move to a floating plan: its app has no key to check out with")
			return
		}
		if errors.Is(err, errStripeBilledPlanChange) {
			// Says what to do next, in order: the portal moves the
			// subscription in Stripe as well, and cancelling alone is
			// not enough — the link stays until it is cut, which is
			// what Unlink does once Stripe confirms the subscription
			// is over.
			response.Conflict(c, "STRIPE_MANAGED",
				"this license is billed by a Stripe subscription: change the plan from the customer portal, which moves the subscription in Stripe too — or cancel the subscription in Stripe and then use Unlink on this license", nil)
			return
		}
		if feedGateRefused(c, err) {
			return
		}
		if feedGateConflict(c, err) {
			return
		}
		if errors.Is(err, sql.ErrNoRows) {
			// The plan, or the licence, was deleted meanwhile.
			response.NotFound(c, "plan not found")
			return
		}
		response.Internal(c, err)
		return
	}
	if moved {
		response.Conflict(c, "LICENSE_CHANGED",
			"the license moved to another plan while you were editing it; reload and try again", nil)
		return
	}
	// Moved to the plan it is on, nothing was written (see above), so
	// there is nothing to record or tell the customer.
	if req.PlanID == oldPlanID {
		response.OK(c, gin.H{"status": "plan_changed", "plan_id": req.PlanID})
		return
	}

	changes := changesWith(changesWith(
		map[string]any{"old_plan_id": oldPlanID, "new_plan_id": req.PlanID},
		"status", newStatus), "valid_until", newValidUntil)
	if newQuantity != 0 {
		changes["old_quantity"], changes["new_quantity"] = oldQuantity, newQuantity
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: id, Action: "plan_changed",
		ActorType: "admin", ActorID: adminID(c),
		Changes: changes,
	})

	if h.Webhook != nil {
		payload := map[string]any{"license_id": id, "old_plan_id": oldPlanID, "new_plan_id": req.PlanID}
		if newQuantity != 0 {
			payload["old_quantity"], payload["new_quantity"] = oldQuantity, newQuantity
		}
		h.Webhook.Dispatch(c, l.ProductID, "plan.changed", payload)
	}

	if h.Email != nil && l.Email != "" {
		productName := ""
		if prod, perr := h.Store.FindProductByID(c, l.ProductID); perr == nil {
			productName = prod.Name
		}
		h.Email.SendPlanChanged(l.Email, productName, oldPlan.Name, plan.Name)
	}

	response.OK(c, gin.H{"status": "plan_changed", "plan_id": req.PlanID})
}

// ─── Settings ───

// settingsWritable lists the keys the dashboard may write. Anything
// else is rejected so a typo can't quietly create a dead row.
var settingsWritable = map[string]bool{
	"site_name": true, "timezone": true, "language": true, "brand_color": true, "logo_url": true,
	"signup_mode":                  true,
	service.ReminderDaysSetting:    true,
	"maintenance_features_enabled": true,
	"feed_url_ttl_bound":           true,
	// Email. Each provider owns an independent, namespaced config; the
	// env vars are the fallback when nothing is set here (see
	// EmailService.resolve). email_provider only selects which one is
	// active.
	"email_provider":        true,
	"smtp_from":             true,
	"smtp_host":             true,
	"smtp_port":             true,
	"smtp_username":         true,
	"smtp_password":         true, // secret (see settingsSecret)
	"cloudflare_from":       true,
	"cloudflare_account_id": true,
	"cloudflare_api_token":  true, // secret (see settingsSecret)
}

// The on/off switch of every automated email an admin may turn off
// (service.ToggleableEmails) is writable, and only as "true" or "false"
// so a typo cannot silently leave a switch in an unknown state.
func init() {
	for _, kind := range service.ToggleableEmails {
		key := service.NotifySettingKey(kind)
		settingsWritable[key] = true
		settingsEnum[key] = []string{"true", "false"}
	}
	// Every email Keygate sends has an editable body and subject. The
	// keys come from the service's list, so an email added there is
	// editable here without a second list to keep in step.
	for _, key := range service.TemplateKeys() {
		settingsWritable["email_template_"+key] = true
		settingsWritable["email_subject_"+key] = true
	}
}

// settingsSecret lists keys that can be written but never read back.
// GetSettings reports only whether a value is stored; a blank
// submission means "leave it alone", because a form that cannot show
// the current value would otherwise wipe it on every save.
//
// The email credentials live here: the SMTP password and the
// Cloudflare API token. They are encrypted at rest (store layer) and
// GetSettings reports only whether each is set, never the value.
var settingsSecret = map[string]bool{
	"cloudflare_api_token": true,
	"smtp_password":        true,
}

// settingsEnum lists the settings whose value is a fixed choice rather
// than free text. Saving a typo here fails quietly and in the unsafe
// direction: signupAllowed reads anything that is not exactly
// "licensed_only" as open registration, so "licensedonly" would report
// saved while leaving the endpoint open to strangers.
var settingsEnum = map[string][]string{
	"signup_mode":    {"open", "licensed_only"},
	"email_provider": {"smtp", "cloudflare"},
}

// settingsServerOwned lists keys the server writes for itself — the
// Stripe webhook auto-setup stores the endpoint id and signing secret
// here, and setup records setup_complete. They are neither readable nor
// writable over the API.
//
// Leaving them in the GET response also broke saving outright: the
// dashboard seeds its form from that response and PUTs the whole map
// back, so once Stripe was configured every save failed with
// "unknown setting: stripe_webhook_secret".
var settingsServerOwned = map[string]bool{
	"stripe_webhook_secret":                true,
	"stripe_webhook_endpoint_id":           true,
	"stripe_webhook_secret_previous":       true,
	"stripe_webhook_secret_previous_until": true,
	"stripe_webhook_retire_endpoint_id":    true,
	"setup_complete":                       true,
}

func (h *AdminHandler) GetSettings(c *gin.Context) {
	settings, err := h.Store.GetSettings(c)
	if err != nil {
		response.Internal(c, err)
		return
	}

	// An admin-scoped API key reaches this endpoint too, so the
	// response must not double as a way to read secrets back out of
	// the database.
	out := make(map[string]string, len(settings))
	secretsSet := make(map[string]bool, len(settingsSecret))
	for k := range settingsSecret {
		secretsSet[k] = false
	}
	for k, v := range settings {
		switch {
		case settingsServerOwned[k]:
			continue
		case settingsSecret[k]:
			secretsSet[k] = v != ""
		default:
			out[k] = v
		}
	}

	// The dashboard shows the effective email config (provider, and
	// whether it came from the DB or the env fallback) so an admin can
	// tell "not set up" from "set up but broken" before pressing test.
	email := gin.H{"configured": false, "provider": "smtp", "source": "env", "host": "", "from": ""}
	if h.Email != nil {
		st := h.Email.Status()
		email = gin.H{
			"configured": st.Configured, "provider": st.Provider,
			"source": st.Source, "host": st.Host, "from": st.From,
		}
	}
	response.OK(c, gin.H{"settings": out, "secrets_set": secretsSet, "email": email})
}

// emailWriteTouchesConfig reports whether a settings write changes any
// email configuration key, so validation runs on those saves even when
// email_provider itself is unchanged.
func emailWriteTouchesConfig(writes map[string]string) bool {
	for k := range writes {
		if k == "email_provider" || strings.HasPrefix(k, "smtp_") || strings.HasPrefix(k, "cloudflare_") {
			return true
		}
	}
	return false
}

// validateEmailProvider returns "" when the chosen provider has every
// field it needs (merging this save with what is already stored), or a
// human message naming what is missing. Secrets count as present if
// they are in this save or already stored (a blank secret means "keep
// the existing one").
func (h *AdminHandler) validateEmailProvider(c *gin.Context, provider string, writes map[string]string) string {
	stored, _ := h.Store.GetSettings(c)
	has := func(key string) bool {
		if v, ok := writes[key]; ok {
			return strings.TrimSpace(v) != ""
		}
		return strings.TrimSpace(stored[key]) != ""
	}
	switch provider {
	case "smtp":
		if !has("smtp_from") {
			return "a From address is required (smtp_from)"
		}
		if !has("smtp_host") {
			return "SMTP host is required for the smtp provider (smtp_host)"
		}
	case "cloudflare":
		if !has("cloudflare_from") {
			return "a From address is required (cloudflare_from)"
		}
		if !has("cloudflare_account_id") {
			return "Cloudflare account ID is required (cloudflare_account_id)"
		}
		if !has("cloudflare_api_token") {
			return "Cloudflare API token is required (cloudflare_api_token)"
		}
	}
	return ""
}

// brandColorPattern is a CSS hex colour, the only form the colour
// picker writes.
var brandColorPattern = regexp.MustCompile(`^#([0-9a-fA-F]{3}|[0-9a-fA-F]{6})$`)

// brandingProblem checks the branding settings that public /config hands
// to every page: the logo must be an http(s) URL or a path on this site,
// and the colour a hex value. Empty clears either. It returns the reason
// a value is refused, or "".
func brandingProblem(key, val string) string {
	if val == "" {
		return ""
	}
	switch key {
	case "logo_url":
		if strings.HasPrefix(val, "/") && !strings.HasPrefix(val, "//") && len(val) <= 2048 {
			return ""
		}
		if err := apperr.ValidateHTTPURL("logo_url", val); err != nil {
			return "logo_url must be a full http(s) URL or a path starting with /"
		}
	case "brand_color":
		if !brandColorPattern.MatchString(val) {
			return "brand_color must be a hex colour such as #7c3aed"
		}
	}
	return ""
}

func (h *AdminHandler) UpdateSettings(c *gin.Context) {
	var req struct {
		Settings map[string]string `json:"settings" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "settings map is required")
		return
	}

	for key, val := range req.Settings {
		if !settingsWritable[key] {
			response.BadRequest(c, "unknown setting: "+key)
			return
		}
		if allowed, ok := settingsEnum[key]; ok && !slices.Contains(allowed, val) {
			response.BadRequest(c, "invalid value for "+key+": "+val)
			return
		}
		if msg := brandingProblem(key, val); msg != "" {
			response.BadRequest(c, msg)
			return
		}
	}

	// Blank secret means "unchanged", so an ordinary form save doesn't
	// wipe a password the form was never able to display. Removing one
	// is a separate, explicit call — see ClearSecretSetting.
	writes := make(map[string]string, len(req.Settings))
	for key, val := range req.Settings {
		if settingsSecret[key] && val == "" {
			continue
		}
		writes[key] = val
	}
	if len(writes) == 0 {
		response.OK(c, gin.H{"status": "saved"})
		return
	}

	// Changing any email field must not silently disable email. This
	// runs whenever the save touches an email field, not only when it
	// carries email_provider — the dashboard sends only changed keys,
	// so clearing smtp_host on an already-configured install would
	// otherwise slip through and stop all mail. The active provider is
	// the one in this save, or the one already stored, and its required
	// fields are validated against the merged (write + stored) config.
	if emailWriteTouchesConfig(writes) {
		provider := writes["email_provider"]
		if provider == "" {
			stored, err := h.Store.GetSetting(c, "email_provider")
			// ErrNoRows is a genuine "no provider set" (fresh install) —
			// treat as empty and let a full config be validated below. Any
			// other read error must NOT be swallowed: proceeding as if no
			// provider were set skips required-field validation, so a save
			// that clears smtp_host would persist a config that silently
			// disables email. Fail the request instead.
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				response.Internal(c, err)
				return
			}
			provider = stored
		}
		provider = strings.TrimSpace(provider)
		if provider != "" {
			if msg := h.validateEmailProvider(c, provider, writes); msg != "" {
				response.BadRequest(c, msg)
				return
			}
		}
	}
	// The wait a gated feed imposes is measured against this, so a
	// value that does not parse — or one that is zero, negative or
	// absurd — would end the wait early or never. Lowering it is
	// allowed: it is how an operator says the longer-lived links are
	// gone, after every replica has moved to the shorter TTL.
	if v, ok := writes[store.SettingFeedURLTTLBound]; ok {
		d, perr := store.ParseDurationSetting(store.SettingFeedURLTTLBound, v)
		if perr != nil {
			response.BadRequest(c, store.SettingFeedURLTTLBound+" must be a positive duration of at most "+
				store.MaxDurationSetting.String()+", such as 24h0m0s: the wait before an update period may be sold is measured against it")
			return
		}
		writes[store.SettingFeedURLTTLBound] = d.String()
	}

	// Reminder days are stored normalised ("7,3,1"): whole days 1–90,
	// deduplicated, largest first. A bad list is refused here rather
	// than read back as the default at send time, where nobody sees it.
	if v, ok := writes[service.ReminderDaysSetting]; ok {
		days, err := service.ParseReminderDays(v)
		if err != nil {
			response.BadRequest(c, err.Error())
			return
		}
		writes[service.ReminderDaysSetting] = service.FormatReminderDays(days)
	}

	// A custom email template that does not parse is not rejected by
	// anything downstream: the renderer gives up and mails the
	// template source, so the customer receives "{{.LicenseKey}}"
	// where their key should be. Empty means "back to the default".
	for key, value := range writes {
		if value == "" {
			continue
		}
		isTemplate, isSubject := strings.HasPrefix(key, "email_template_"), strings.HasPrefix(key, "email_subject_")
		if !isTemplate && !isSubject {
			continue
		}
		// A value saved before (under older, looser rules) and sent back
		// unchanged is not re-judged: a client that reads the settings
		// and writes them all back must not be refused for it.
		if stored, err := h.Store.GetSetting(c, key); err == nil && stored == value {
			continue
		}
		// Rendered with sample values, not only parsed: html/template
		// rejects some templates only when executed.
		if name, ok := strings.CutPrefix(key, "email_template_"); ok {
			if err := service.ValidateTemplate(name, value); err != nil {
				response.BadRequest(c, key+" is not a valid template: "+err.Error())
				return
			}
		}
		// A subject is a header: one line, and the same variable check.
		if name, ok := strings.CutPrefix(key, "email_subject_"); ok {
			if err := service.ValidateSubject(name, value); err != nil {
				response.BadRequest(c, key+" is not a valid subject: "+err.Error())
				return
			}
		}
	}

	if err := h.Store.SetSettings(c, writes); err != nil {
		// A missing master key is an operator config problem, not a
		// server fault: say so plainly instead of a bare 500.
		if errors.Is(err, store.ErrSecretEncryptionUnavailable) {
			response.Err(c, http.StatusServiceUnavailable, "ENCRYPTION_NOT_CONFIGURED",
				"cannot store email credentials without an encryption key — set RELEASE_KEY_ENCRYPTION_KEY and restart")
			return
		}
		response.Internal(c, err)
		return
	}

	keys := make([]string, 0, len(writes))
	for k := range writes {
		keys = append(keys, k)
	}
	h.Store.Audit(c, &model.AuditLog{
		Entity: "settings", EntityID: "system", Action: "updated",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"keys": keys},
	})

	response.OK(c, gin.H{"status": "saved"})
}

// ClearSecretSetting removes a stored secret. UpdateSettings treats a
// blank value as "leave it alone" — otherwise every save from a form
// that cannot display the current value would wipe it — so deleting one
// needs its own call. Restricted to settingsSecret: the server-owned
// Stripe keys must not be clearable, since dropping the signing secret
// would silently break webhook verification.
func (h *AdminHandler) ClearSecretSetting(c *gin.Context) {
	key := c.Param("key")
	if !settingsSecret[key] {
		response.NotFound(c, "no such secret setting")
		return
	}

	if err := h.Store.DeleteSetting(c, key); err != nil {
		response.Internal(c, err)
		return
	}

	h.Store.Audit(c, &model.AuditLog{
		Entity: "settings", EntityID: "system", Action: "secret_cleared",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"key": key},
	})

	response.OK(c, gin.H{"status": "cleared", "key": key})
}

// RunMeteredSync triggers one drain pass of the Stripe meter-event
// queue on demand. Useful for operators who just attached an
// entitlement to a Stripe meter, or fixed it, and want to ship the
// backlog immediately, rows waiting out earlier failures included, and
// for end-to-end tests that don't want to wait for the 5-minute loop.
func (h *AdminHandler) RunMeteredSync(c *gin.Context) {
	if h.Metered == nil {
		response.Err(c, http.StatusServiceUnavailable, "METERED_SYNC_NOT_AVAILABLE",
			"metered billing syncer is not wired on this server")
		return
	}
	// skipped: another pass, on this replica or another, is draining the
	// queue now; it pushes what this one would have.
	pushed, ran, err := h.Metered.TryRunNow(c.Request.Context(), 200)
	if err != nil {
		response.Internal(c, err)
		return
	}
	response.OK(c, gin.H{"pushed": pushed, "skipped": !ran})
}

// RunExpiryChecks triggers one full pass of the lifecycle checker on
// demand. Useful for admins (apply new grace_days immediately, debug
// "did expiry mailer run last night?") and for end-to-end tests of the
// expiring / dunning / renewal email paths that are otherwise on an
// hourly cron.
func (h *AdminHandler) RunExpiryChecks(c *gin.Context) {
	if h.Expiry == nil {
		response.Err(c, http.StatusServiceUnavailable, "EXPIRY_NOT_AVAILABLE",
			"expiry checker is not wired on this server")
		return
	}
	h.Expiry.RunAll(c.Request.Context())
	response.OK(c, gin.H{"status": "ran"})
}

// SendTestEmail sends a real test message through the configured SMTP
// server so the admin can verify host/port/credentials end-to-end.
// Body: { "to": "user@example.com" } — optional; defaults to the
// logged-in admin's own email address.
func (h *AdminHandler) SendTestEmail(c *gin.Context) {
	if h.Email == nil || !h.Email.IsConfigured() {
		response.Err(c, http.StatusServiceUnavailable, "EMAIL_NOT_CONFIGURED",
			"email is not configured — set it up in Settings, or via SMTP_* env vars")
		return
	}
	var req struct {
		To string `json:"to"`
	}
	_ = c.ShouldBindJSON(&req) // body optional
	to := strings.TrimSpace(req.To)
	if to == "" {
		if v, ok := c.Get("email"); ok {
			to, _ = v.(string)
		}
	}
	if err := apperr.ValidateEmail(to); err != nil {
		response.BadRequest(c, err.Message)
		return
	}
	if err := h.Email.Send(to,
		"Keygate test email",
		`<p>Hello! This is a test email from Keygate.</p>`+
			`<p>If you can read this, your SMTP setup is working.</p>`); err != nil {
		response.Err(c, http.StatusBadGateway, "EMAIL_SEND_FAILED", err.Error())
		return
	}
	response.OK(c, gin.H{"status": "sent", "to": to})
}

// GetEmailTemplates returns every email's body and subject (custom from
// DB + the defaults), its group and the variables it may use. order
// lists the keys in the order the dashboard shows them. A failed read is
// an error, not "not customised": the editor would offer the default and
// a save would overwrite the real custom template.
func (h *AdminHandler) GetEmailTemplates(c *gin.Context) {
	type templateInfo struct {
		Custom         string   `json:"custom"`
		Default        string   `json:"default"`
		SubjectCustom  string   `json:"subject_custom"`
		SubjectDefault string   `json:"subject_default"`
		Group          string   `json:"group"`
		Variables      []string `json:"variables"`
	}

	all := service.Templates()
	result := make(map[string]templateInfo, len(all))
	order := make([]string, len(all))
	for i, t := range all {
		custom, err := h.Store.GetSetting(c, "email_template_"+t.Key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			response.Internal(c, err)
			return
		}
		subject, err := h.Store.GetSetting(c, "email_subject_"+t.Key)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			response.Internal(c, err)
			return
		}
		result[t.Key] = templateInfo{
			Custom: custom, Default: t.Body,
			SubjectCustom: subject, SubjectDefault: t.Subject,
			Group: t.Group, Variables: t.Variables,
		}
		order[i] = t.Key
	}

	response.OK(c, gin.H{"templates": result, "order": order})
}

// ─── Team (Admin Management) ───

// ListTeamMembers returns all platform admins (owner + admin roles).
func (h *AdminHandler) ListTeamMembers(c *gin.Context) {
	page := listPage(c)
	admins, total, err := h.Store.ListAdmins(c, page)
	if err != nil {
		response.Internal(c, err)
		return
	}
	listOK(c, "members", admins, total, page)
}

// InviteTeamMember sets a user's team role to admin or owner, creating a
// plain placeholder user first for an address not seen yet. Every grant,
// and demoting an owner to admin, runs through SetRoleAtomic. Only owners
// can invite.
func (h *AdminHandler) InviteTeamMember(c *gin.Context) {
	// Only owner can manage team
	actorEmail, ok := c.Get("email")
	if !ok {
		response.Unauthorized(c, "unauthorized")
		return
	}
	actorUser, err := h.Store.FindUserByEmail(c, actorEmail.(string))
	if err != nil || actorUser.Role != model.RoleOwner {
		response.Forbidden(c, "only the owner can manage team members")
		return
	}

	var req struct {
		Email string `json:"email" binding:"required"`
		Role  string `json:"role"` // "admin" (default) or "owner"
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "email is required")
		return
	}

	// Normalize before validation + lookups so case variants don't
	// create duplicate user rows or skip the self-invite guard.
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if appErr := apperr.ValidateEmail(req.Email); appErr != nil {
		response.BadRequest(c, appErr.Message)
		return
	}

	role := req.Role
	if role == "" {
		role = model.RoleAdmin
	}
	if role != model.RoleAdmin && role != model.RoleOwner {
		response.BadRequest(c, "role must be 'admin' or 'owner'")
		return
	}

	// Cannot invite yourself. EqualFold so "Owner@x.com" still trips
	// the guard even if the actor row was stored mixed-case.
	if strings.EqualFold(req.Email, actorUser.Email) {
		response.BadRequest(c, "cannot change your own role via invite")
		return
	}

	// Find or create user. Only a request that changed the role writes
	// the audit entry and sends the email, so repeated or concurrent
	// clicks do not spam the invitee.
	user, err := h.Store.FindUserByEmail(c, req.Email)
	if err != nil {
		// Not seen yet: a plain placeholder row (the name arrives on first
		// login), raised below like any other user, so the grant also runs
		// under the team lock and its actor check.
		if err := h.Store.CreatePlaceholderUser(c, req.Email); err != nil {
			response.Internal(c, err)
			return
		}
		if user, err = h.Store.FindUserByEmail(c, req.Email); err != nil {
			response.Internal(c, err)
			return
		}
	}
	// Under the team lock: inviting an owner as admin demotes them, and
	// must not leave the install without an owner. The lock also decides
	// whether anything changed, so concurrent identical invites count once.
	previousRole, changed, err := h.Store.SetRoleAtomic(c, actorUser.ID, user.ID, role)
	if err != nil {
		// A placeholder created above stays as a plain user: harmless,
		// and only left when the actor lost the owner role meanwhile.
		teamRoleError(c, err)
		return
	}
	if user, err = h.Store.FindUserByID(c, user.ID); err != nil {
		response.Internal(c, err)
		return
	}
	if !changed {
		response.OK(c, user)
		return
	}

	h.Store.Audit(c, &model.AuditLog{
		Entity: "team", EntityID: user.ID, Action: "member_invited",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"email": req.Email, "role": role, "previous_role": previousRole},
	})

	// Notify the new admin via email. Best-effort: a send failure
	// does NOT roll back the role grant (OTP login still works
	// out-of-band). The inviter (actor) name is shown so the
	// recipient knows who added them, which helps spot social
	// engineering ("why am I suddenly admin on Keygate?").
	if h.Email != nil {
		siteName, _ := h.Store.GetSetting(c, "site_name")
		if siteName == "" {
			siteName = "Keygate"
		}
		inviter := actorUser.Name
		if inviter == "" {
			inviter = actorUser.Email
		}
		h.Email.SendAdminInvite(req.Email, siteName, inviter, role)
	}

	response.OK(c, user)
}

// teamRoleError answers a failed SetRoleAtomic.
func teamRoleError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, store.ErrLastOwner):
		response.BadRequest(c, "cannot remove the last owner")
	case errors.Is(err, store.ErrNotOwner):
		response.Forbidden(c, "only the owner can manage team members")
	case errors.Is(err, store.ErrUserNotFound):
		response.NotFound(c, "user not found")
	default:
		response.Internal(c, err)
	}
}

// RemoveTeamMember demotes an admin back to regular user.
// Only owners can remove admins. Cannot remove the last owner.
func (h *AdminHandler) RemoveTeamMember(c *gin.Context) {
	actorEmail, ok := c.Get("email")
	if !ok {
		response.Unauthorized(c, "unauthorized")
		return
	}
	actorUser, err := h.Store.FindUserByEmail(c, actorEmail.(string))
	if err != nil || actorUser.Role != model.RoleOwner {
		response.Forbidden(c, "only the owner can manage team members")
		return
	}

	targetID := c.Param("id")

	// Can't remove yourself
	if targetID == actorUser.ID {
		response.BadRequest(c, "cannot remove yourself from the team")
		return
	}

	target, err := h.Store.FindUserByID(c, targetID)
	if err != nil {
		response.NotFound(c, "user not found")
		return
	}

	if !target.IsAdmin() {
		response.BadRequest(c, "user is not a team member")
		return
	}

	// Atomic demote: SetRoleAtomic serialises every team change so the
	// last-owner invariant holds even under racing requests. The
	// non-atomic "count then update" pattern that lived here previously
	// could be tricked into zero owners by two simultaneous calls.
	previousRole, changed, err := h.Store.SetRoleAtomic(c, actorUser.ID, targetID, model.RoleUser)
	if err != nil {
		teamRoleError(c, err)
		return
	}
	if !changed {
		// A concurrent request removed them first; it wrote the audit entry.
		response.OK(c, gin.H{"status": "removed"})
		return
	}

	h.Store.Audit(c, &model.AuditLog{
		Entity: "team", EntityID: targetID, Action: "member_removed",
		ActorType: "admin", ActorID: adminID(c),
		Changes: map[string]any{"email": target.Email, "previous_role": previousRole},
	})

	response.OK(c, gin.H{"status": "removed"})
}

// ExportLicenses exports all licenses as CSV or JSON.
// GET /api/v1/admin/licenses/export?format=csv&product_id=xxx&status=xxx
func (h *AdminHandler) ExportLicenses(c *gin.Context) {
	format := c.DefaultQuery("format", "csv")
	if format != "csv" && format != "json" {
		response.BadRequest(c, "format must be csv or json")
		return
	}

	// A bound key exports its own product's licences only: the export
	// carries every plaintext key, so it must narrow like ListLicenses.
	productID, ok := keyProductFilter(c, c.Query("product_id"))
	if !ok {
		return
	}
	licenses, err := h.Store.ExportLicenses(c, productID, c.Query("status"))
	if err != nil {
		response.Internal(c, err)
		return
	}

	// The export deliberately carries plaintext keys — that is its
	// purpose, e.g. migrating off Keygate. But it is a bulk credential
	// dump, so unlike a single reveal it must leave a trace of who
	// pulled it and how much.
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: "export", Action: "keys_exported",
		ActorType: "admin", ActorID: adminID(c), IPAddress: c.ClientIP(),
		Changes: map[string]any{
			"format": format, "count": len(licenses),
			"product_id": productID, "status": c.Query("status"),
		},
	})

	dateStr := time.Now().Format("2006-01-02")
	// Every plaintext key: not to be kept by a browser or proxy cache,
	// as the single reveal is not.
	c.Header("Cache-Control", "no-store")

	if format == "json" {
		filename := fmt.Sprintf("licenses-%s.json", dateStr)
		c.Header("Content-Type", "application/json")
		c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))

		type exportLicense struct {
			ID         string `json:"id"`
			Email      string `json:"email"`
			Product    string `json:"product"`
			Plan       string `json:"plan"`
			Status     string `json:"status"`
			LicenseKey string `json:"license_key"`
			ValidFrom  string `json:"valid_from"`
			ValidUntil string `json:"valid_until"`
			// UpdatesUntil is the end of a perpetual license's
			// maintenance period; empty means no separate limit. The
			// export exists to migrate off Keygate, so an entitlement
			// the license actually has must travel with it.
			UpdatesUntil string `json:"updates_until"`
			CreatedAt    string `json:"created_at"`
			// Quantity is the seats bought on a plan sold per seat (1
			// otherwise): what the licence holds travels with it.
			Quantity int `json:"quantity"`
		}

		out := make([]exportLicense, 0, len(licenses))
		for _, l := range licenses {
			productName := ""
			if l.Product != nil {
				productName = l.Product.Name
			}
			planName := ""
			if l.Plan != nil {
				planName = l.Plan.Name
			}
			validUntil := ""
			if l.ValidUntil != nil {
				validUntil = l.ValidUntil.Format(time.RFC3339)
			}
			updatesUntil := ""
			if u := l.EffectiveUpdatesUntil(); u != nil {
				updatesUntil = u.Format(time.RFC3339)
			}
			out = append(out, exportLicense{
				ID:           l.ID,
				Email:        l.Email,
				Product:      productName,
				Plan:         planName,
				Status:       l.Status,
				LicenseKey:   h.Store.DecryptLicenseKey(l),
				ValidFrom:    l.ValidFrom.Format(time.RFC3339),
				ValidUntil:   validUntil,
				UpdatesUntil: updatesUntil,
				CreatedAt:    l.CreatedAt.Format(time.RFC3339),
				Quantity:     l.Quantity,
			})
		}

		enc := json.NewEncoder(c.Writer)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			slog.Error("export json encode", "error", err)
		}
		return
	}

	// CSV format
	filename := fmt.Sprintf("licenses-%s.csv", dateStr)
	c.Header("Content-Type", "text/csv")
	c.Header("Content-Disposition", fmt.Sprintf("attachment; filename=%s", filename))

	w := csv.NewWriter(c.Writer)
	defer w.Flush()

	// quantity last, so a reader of the earlier columns by position is
	// unaffected.
	_ = w.Write([]string{"id", "email", "product", "plan", "status", "license_key", "valid_from", "valid_until", "updates_until", "created_at", "quantity"})

	for _, l := range licenses {
		productName := ""
		if l.Product != nil {
			productName = l.Product.Name
		}
		planName := ""
		if l.Plan != nil {
			planName = l.Plan.Name
		}
		validUntil := ""
		if l.ValidUntil != nil {
			validUntil = l.ValidUntil.Format(time.RFC3339)
		}
		updatesUntil := ""
		if u := l.EffectiveUpdatesUntil(); u != nil {
			updatesUntil = u.Format(time.RFC3339)
		}
		_ = w.Write(csvSafeRow([]string{
			l.ID,
			l.Email,
			productName,
			planName,
			l.Status,
			h.Store.DecryptLicenseKey(l),
			l.ValidFrom.Format(time.RFC3339),
			validUntil,
			updatesUntil,
			l.CreatedAt.Format(time.RFC3339),
			strconv.Itoa(l.Quantity),
		}))
	}
}

// csvSafeRow neutralises cells a spreadsheet would run as a formula.
// Email, product and plan names are user-controlled, and "+foo@x.com"
// is a perfectly valid address that Excel treats as =+foo@x.com. A
// leading apostrophe makes the cell literal text.
func csvSafeRow(cells []string) []string {
	for i, c := range cells {
		if c == "" {
			continue
		}
		switch c[0] {
		case '=', '+', '-', '@', '\t', '\r':
			cells[i] = "'" + c
		}
	}
	return cells
}
