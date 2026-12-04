package handler

import (
	"errors"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/service"
	"github.com/tabloy/keygate/internal/store"
	"github.com/tabloy/keygate/pkg/apperr"
	"github.com/tabloy/keygate/pkg/response"
)

// Follow-up emails: the customer's Emails tab (what can be sent by hand,
// what they chose, what they got), the operator's checks in Settings,
// and the public unsubscribe link.

// followupOption is one email the admin may send for a licence, or the
// reason it can't be sent.
type followupOption struct {
	Kind string `json:"kind"`
	// Available is false when the email makes no sense for the licence
	// now; Reason says why.
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
	// OptedOut: the person said no; sending needs the admin to confirm.
	OptedOut bool `json:"opted_out,omitempty"`
}

type followupLicense struct {
	LicenseID string                  `json:"license_id"`
	ProductID string                  `json:"product_id"`
	Product   string                  `json:"product"`
	Plan      string                  `json:"plan"`
	Status    string                  `json:"status"`
	Options   []followupOption        `json:"options"`
	Invites   []*store.PendingInvite  `json:"invites"`
	Releases  []*store.ReleaseForNews `json:"releases"`
}

// GetCustomerFollowups serves the customer's Emails tab.
//
//	GET /api/v1/admin/users/:id/emails
func (h *AdminHandler) GetCustomerFollowups(c *gin.Context) {
	detail, err := h.Store.GetUserDetail(c, c.Param("id"))
	if err != nil || detail.User == nil {
		response.NotFound(c, "user not found")
		return
	}
	email := detail.User.Email
	scope, scoped := boundKeyProduct(c)
	var ids []string
	out := make([]followupLicense, 0, len(detail.Licenses))
	for _, l := range detail.Licenses {
		if scoped && l.ProductID != scope {
			continue
		}
		ids = append(ids, l.ID)
		fl, err := h.followupLicense(c, l)
		if err != nil {
			response.Internal(c, err)
			return
		}
		out = append(out, *fl)
	}
	prefs, err := h.Store.ListEmailPreferences(c, email)
	if err != nil {
		response.Internal(c, err)
		return
	}
	history, err := h.Store.FollowupHistory(c, email, ids, 100)
	if err != nil {
		response.Internal(c, err)
		return
	}
	if scoped {
		prefs = filterProduct(prefs, scope, func(p *model.EmailPreference) string { return p.ProductID })
		history = filterProduct(history, scope, func(f *model.EmailFollowup) string { return f.ProductID })
	}
	// Lists go out as [] rather than null, for the dashboard.
	if prefs == nil {
		prefs = []*model.EmailPreference{}
	}
	if history == nil {
		history = []*model.EmailFollowup{}
	}
	emailReady := h.Email != nil && h.Email.IsConfigured()
	response.OK(c, gin.H{
		"email": email, "licenses": out, "preferences": prefs, "history": history, "email_configured": emailReady,
	})
}

// boundKeyProduct names the product an API key is bound to, if the
// request uses such a key.
func boundKeyProduct(c *gin.Context) (string, bool) {
	v, ok := c.Get("api_key")
	if !ok {
		return "", false
	}
	ak, ok := v.(*model.APIKey)
	if !ok || ak == nil || ak.ProductID == "" {
		return "", false
	}
	return ak.ProductID, true
}

func filterProduct[T any](in []T, productID string, pid func(T) string) []T {
	out := in[:0]
	for _, v := range in {
		if pid(v) == productID {
			out = append(out, v)
		}
	}
	return out
}

func (h *AdminHandler) followupLicense(c *gin.Context, l *model.License) (*followupLicense, error) {
	fl := &followupLicense{LicenseID: l.ID, ProductID: l.ProductID, Status: l.Status,
		Invites: []*store.PendingInvite{}, Releases: []*store.ReleaseForNews{}}
	if l.Product != nil {
		fl.Product = l.Product.Name
	}
	if l.Plan != nil {
		fl.Plan = l.Plan.Name
	}
	facts, err := h.Store.LicenseFollowupFacts(c, l.ID)
	if err != nil {
		return nil, err
	}
	invites, err := h.Store.ListPendingInvites(c, l.ID)
	if err != nil {
		return nil, err
	}
	fl.Invites = append(fl.Invites, invites...)
	rels, err := h.Store.ListStableReleases(c, l.ProductID, 10)
	if err != nil {
		return nil, err
	}
	fl.Releases = append(fl.Releases, rels...)
	prefState := func(cat string) string {
		p, err := h.Store.GetEmailPreference(c, l.Email, l.ProductID, cat)
		if err != nil || p == nil {
			return ""
		}
		return p.State
	}
	news, reminders := prefState(model.EmailCategoryNews), prefState(model.EmailCategoryReminders)
	for _, kind := range model.FollowupKinds {
		o := followupOption{Kind: kind, Available: true}
		no := func(reason string) { o.Available, o.Reason = false, reason }
		switch kind {
		case model.FollowupNotInstalled:
			if !facts.Installable {
				no("this product is not installed on devices")
			} else if facts.FirstActivatedAt != nil {
				no("already installed")
			}
		case model.FollowupWentQuiet:
			if facts.Activations == 0 {
				no("no installations")
			}
		case model.FollowupLimitReached:
			if facts.MaxActivations <= 0 || facts.Activations < facts.MaxActivations {
				no("not at its installation limit")
			}
		case model.FollowupInvitePending:
			if len(invites) == 0 {
				no("no team invites waiting")
			}
		case model.NewsUpgrade:
			if !facts.SelfSignup || facts.Paid {
				no("not on a free sign-up plan")
			}
		case model.NewsWinback:
			if facts.EndedAt == nil {
				no("this licence has not ended")
			} else if news != "yes" {
				no("needs a recorded yes to news emails")
			}
		case model.NewsRelease:
			if len(rels) == 0 {
				no("no published stable release")
			}
		}
		switch model.FollowupCategory(kind) {
		case model.EmailCategoryNews:
			o.OptedOut = news == "no"
		case model.EmailCategoryReminders:
			o.OptedOut = reminders == "no"
		}
		fl.Options = append(fl.Options, o)
	}
	return fl, nil
}

// SendCustomerFollowup sends one follow-up by hand.
//
//	POST /api/v1/admin/licenses/:id/followups
//	{kind, seat_id?, release_id?, confirm_override?}
func (h *AdminHandler) SendCustomerFollowup(c *gin.Context) {
	id := c.Param("id")
	if !h.checkLicenseScope(c, id) {
		return
	}
	var req struct {
		Kind            string `json:"kind" binding:"required"`
		SeatID          string `json:"seat_id"`
		ReleaseID       string `json:"release_id"`
		ConfirmOverride bool   `json:"confirm_override"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "kind is required")
		return
	}
	if !model.IsFollowupKind(req.Kind) {
		response.BadRequest(c, "unknown email: "+req.Kind)
		return
	}
	if h.Email == nil || !h.Email.IsConfigured() || h.Expiry == nil {
		response.Err(c, http.StatusServiceUnavailable, "EMAIL_NOT_CONFIGURED", "email is not set up, so no mail can be sent")
		return
	}
	l, err := h.Store.FindLicenseByID(c, id)
	if err != nil {
		response.NotFound(c, "license not found")
		return
	}
	f, err := h.Expiry.SendManualFollowup(c, service.ManualFollowup{
		Kind: req.Kind, License: l, SeatID: req.SeatID, ReleaseID: req.ReleaseID,
		Override: req.ConfirmOverride, ActorID: adminID(c),
	})
	switch {
	case errors.Is(err, service.ErrFollowupOptedOut):
		response.Err(c, http.StatusConflict, "OPTED_OUT",
			"this customer turned these emails off; sending anyway can break spam laws, so it needs confirm_override")
		return
	case errors.Is(err, service.ErrFollowupNeedsYes):
		response.Err(c, http.StatusConflict, "NEEDS_CONSENT", "win-back is only sent to people who said yes to news emails")
		return
	case errors.Is(err, service.ErrFollowupNotApplicable):
		response.Err(c, http.StatusConflict, "NOT_APPLICABLE", "this email does not apply to this licence now")
		return
	case err != nil:
		response.Internal(c, err)
		return
	}
	// Written now, not in a goroutine that may lose it: a hand-sent
	// email over a "no" is the record an operator may have to show.
	h.Store.Audit(c, &model.AuditLog{
		Entity: "license", EntityID: l.ID, Action: "followup_sent", ProductID: l.ProductID,
		ActorType: "admin", ActorID: adminID(c), IPAddress: c.ClientIP(),
		Changes: map[string]any{"kind": req.Kind, "email": f.Email, "override": f.Override, "followup_id": f.ID},
	})
	response.OK(c, gin.H{"queued": true, "followup": f})
}

// GetFollowupReach answers "who would get this email if switched on".
//
//	GET /api/v1/admin/followups/reach?kind=
func (h *AdminHandler) GetFollowupReach(c *gin.Context) {
	// Counts and lists customers of every product: not for a key bound
	// to one product.
	if _, scoped := boundKeyProduct(c); scoped {
		response.Forbidden(c, "not available to a product-bound API key")
		return
	}
	if h.Expiry == nil {
		response.Internal(c, errors.New("follow-ups are not available"))
		return
	}
	kind := c.Query("kind")
	total, sample, err := h.Expiry.FollowupReach(c, kind, 20)
	if errors.Is(err, service.ErrFollowupNotApplicable) {
		response.BadRequest(c, "unknown email: "+kind)
		return
	}
	if err != nil {
		response.Internal(c, err)
		return
	}
	if sample == nil {
		sample = []string{}
	}
	if sample == nil {
		sample = []string{}
	}
	response.OK(c, gin.H{"kind": kind, "total": total, "sample": sample, "audience": service.NewsAudience(c, h.Store)})
}

// SendFollowupTest mails the signed-in admin a sample copy.
//
//	POST /api/v1/admin/followups/test {kind}
func (h *AdminHandler) SendFollowupTest(c *gin.Context) {
	if _, scoped := boundKeyProduct(c); scoped {
		response.Forbidden(c, "not available to a product-bound API key")
		return
	}
	var req struct {
		Kind string `json:"kind" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !model.IsFollowupKind(req.Kind) {
		response.BadRequest(c, "a known email kind is required")
		return
	}
	if h.Email == nil || !h.Email.IsConfigured() || h.Expiry == nil {
		response.Err(c, http.StatusServiceUnavailable, "EMAIL_NOT_CONFIGURED", "email is not set up")
		return
	}
	to := ""
	if v, ok := c.Get("email"); ok {
		to, _ = v.(string)
	}
	if err := apperr.ValidateEmail(to); err != nil {
		response.BadRequest(c, "this account has no email address to send the test to")
		return
	}
	if err := h.Expiry.SendFollowupTest(c, req.Kind, to); err != nil {
		response.Err(c, http.StatusBadGateway, "EMAIL_SEND_FAILED", err.Error())
		return
	}
	response.OK(c, gin.H{"status": "sent", "to": to})
}

// ─── Unsubscribe (public) ───

// UnsubscribeHandler serves the "turn these emails off" link. Opening
// the link never changes anything (mail scanners open links): the page
// asks, and a POST answers. The POST is also RFC 8058's one-click
// unsubscribe, which mail apps send with no login and expect no
// redirect from.
type UnsubscribeHandler struct {
	Store   *store.Store
	Email   *service.EmailService
	Webhook *service.WebhookService
}

func (h *UnsubscribeHandler) token(c *gin.Context) (email, productID, category string, ok bool) {
	email, productID, category, err := h.Email.ParseUnsubscribeToken(c, c.Query("t"))
	if errors.Is(err, service.ErrBadUnsubscribeToken) {
		response.Err(c, http.StatusNotFound, "INVALID_LINK", "this link is not valid")
		return "", "", "", false
	}
	if err != nil {
		response.Internal(c, err)
		return "", "", "", false
	}
	return email, productID, category, true
}

// maskEmail shows enough of an address for its owner to recognise it.
func maskEmail(e string) string {
	local, domain, ok := strings.Cut(e, "@")
	if !ok || local == "" {
		return "***"
	}
	return local[:1] + "***@" + domain
}

// Get describes what the link turns off and its current state.
//
//	GET /api/v1/email/unsubscribe?t=
func (h *UnsubscribeHandler) Get(c *gin.Context) {
	email, productID, category, ok := h.token(c)
	if !ok {
		return
	}
	name := ""
	if p, err := h.Store.FindProductByID(c, productID); err == nil && p != nil {
		name = p.Name
	}
	p, err := h.Store.GetEmailPreference(c, email, productID, category)
	if err != nil {
		response.Internal(c, err)
		return
	}
	state := ""
	// The link can only undo a "no" it recorded itself; any other "no"
	// is the person's to change in the portal.
	canUndo := false
	if p != nil {
		state = p.State
		canUndo = p.State == "no" && p.Source == "unsubscribe"
	}
	c.Header("Cache-Control", "no-store")
	response.OK(c, gin.H{"email": maskEmail(email), "product": name, "category": category, "state": state, "can_undo": canUndo})
}

// Post records the answer: "no" by default (one-click and the page's
// button), "yes" to undo.
//
//	POST /api/v1/email/unsubscribe?t=   body: List-Unsubscribe=One-Click | {"state":"yes"}
func (h *UnsubscribeHandler) Post(c *gin.Context) {
	email, productID, category, ok := h.token(c)
	if !ok {
		return
	}
	undo := false
	if strings.HasPrefix(c.ContentType(), "application/json") {
		var req struct {
			State string `json:"state"`
		}
		if err := c.ShouldBindJSON(&req); err == nil && req.State == "yes" {
			undo = true
		}
	}
	// The link never expires and can be forwarded, so it only ever takes
	// consent away: its undo restores the answer the "no" replaced and
	// never records a new yes (that takes the signed-in portal).
	state := "no"
	var changed bool
	var err error
	if undo {
		state, changed, err = h.Store.UndoUnsubscribe(c, email, productID, category)
	} else {
		changed, err = h.Store.SetEmailPreference(c, email, productID, category, state, "unsubscribe")
	}
	if err != nil {
		response.Internal(c, err)
		return
	}
	if changed {
		action := "email_preference_" + state
		if undo {
			action = "email_preference_restored"
		}
		h.Store.Audit(c, &model.AuditLog{
			Entity: "email_preference", EntityID: email, Action: action,
			ActorType: "customer", IPAddress: c.ClientIP(), ProductID: productID,
			Changes: map[string]any{"category": category, "state": state, "source": "unsubscribe"},
		})
		h.Webhook.Dispatch(c, productID, model.EventEmailPreferencesChanged, map[string]any{
			"email": email, "category": category, "state": state, "source": "unsubscribe",
		})
	}
	c.Header("Cache-Control", "no-store")
	response.OK(c, gin.H{"category": category, "state": state})
}

// ─── Customer portal ───

// PortalEmailPreferences lists the signed-in customer's choices, one row
// per product they hold a licence for.
//
//	GET /api/v1/portal/email-preferences
func (h *UnsubscribeHandler) PortalGet(c *gin.Context) {
	email := portalEmail(c)
	if email == "" {
		response.Unauthorized(c, "unauthorized")
		return
	}
	licenses, err := h.Store.ListLicensesByEmail(c, email)
	if err != nil {
		response.Internal(c, err)
		return
	}
	prefs, err := h.Store.ListEmailPreferences(c, email)
	if err != nil {
		response.Internal(c, err)
		return
	}
	type row struct {
		ProductID string `json:"product_id"`
		Product   string `json:"product"`
		News      string `json:"news"`
		Reminders string `json:"reminders"`
	}
	seen := map[string]bool{}
	rows := []row{}
	for _, l := range licenses {
		if seen[l.ProductID] || !strings.EqualFold(l.Email, email) {
			continue
		}
		seen[l.ProductID] = true
		r := row{ProductID: l.ProductID}
		if l.Product != nil {
			r.Product = l.Product.Name
		}
		for _, p := range prefs {
			if p.ProductID == l.ProductID {
				if p.Category == model.EmailCategoryNews {
					r.News = p.State
				} else {
					r.Reminders = p.State
				}
			}
		}
		rows = append(rows, r)
	}
	if rows == nil {
		rows = []row{}
	}
	response.OK(c, gin.H{"products": rows})
}

// PortalPut records a choice made in the portal.
//
//	PUT /api/v1/portal/email-preferences {product_id, category, state}
func (h *UnsubscribeHandler) PortalPut(c *gin.Context) {
	email := portalEmail(c)
	if email == "" {
		response.Unauthorized(c, "unauthorized")
		return
	}
	var req struct {
		ProductID string `json:"product_id" binding:"required"`
		Category  string `json:"category" binding:"required"`
		State     string `json:"state" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "product_id, category and state are required")
		return
	}
	if (req.Category != model.EmailCategoryNews && req.Category != model.EmailCategoryReminders) ||
		(req.State != "yes" && req.State != "no") {
		response.BadRequest(c, "category must be news or reminders, state yes or no")
		return
	}
	// Only for a product the customer holds a licence for.
	licenses, err := h.Store.ListLicensesByEmail(c, email)
	if err != nil {
		response.Internal(c, err)
		return
	}
	owns := false
	for _, l := range licenses {
		if l.ProductID == req.ProductID && strings.EqualFold(l.Email, email) {
			owns = true
		}
	}
	if !owns {
		response.NotFound(c, "no licence for this product")
		return
	}
	changed, err := h.Store.SetEmailPreference(c, email, req.ProductID, req.Category, req.State, "portal")
	if err != nil {
		response.Internal(c, err)
		return
	}
	if changed {
		h.Store.Audit(c, &model.AuditLog{
			Entity: "email_preference", EntityID: store.NormalizeEmail(email), Action: "email_preference_" + req.State,
			ActorType: "portal_user", IPAddress: c.ClientIP(), ProductID: req.ProductID,
			Changes: map[string]any{"category": req.Category, "state": req.State, "source": "portal"},
		})
		h.Webhook.Dispatch(c, req.ProductID, model.EventEmailPreferencesChanged, map[string]any{
			"email": store.NormalizeEmail(email), "category": req.Category, "state": req.State, "source": "portal",
		})
	}
	response.OK(c, gin.H{"product_id": req.ProductID, "category": req.Category, "state": req.State})
}

func portalEmail(c *gin.Context) string {
	v, _ := c.Get("email")
	s, _ := v.(string)
	return s
}
