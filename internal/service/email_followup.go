package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/tabloy/keygate/internal/model"
)

// Follow-up emails: the seven emails that react to what a customer does
// (see model.FollowupKinds). Their wording is editable in Admin → Email
// Templates like every other email; the news and reminder ones carry a
// signed link that turns that kind of email off.

// FollowupData is what a follow-up template can show. Fields that do
// not apply to a kind are left empty.
type FollowupData struct {
	Product     string
	Plan        string
	Days        int
	Version     string
	InvitedAt   string
	Inviter     string
	DownloadURL string
	// Category is the preference the unsubscribe link turns off; empty
	// for the limit email, which has no such link.
	Category  string
	Email     string
	ProductID string
}

// followupDefaults pairs each kind's default template with its subject.
var followupDefaults = map[string]struct {
	tmpl    string
	subject func(d FollowupData) string
}{
	model.FollowupNotInstalled: {tmplFollowupNotInstalled, func(d FollowupData) string {
		return "Getting started with " + d.Product
	}},
	model.FollowupWentQuiet: {tmplFollowupWentQuiet, func(d FollowupData) string {
		return d.Product + ": we haven't heard from your installation"
	}},
	model.FollowupInvitePending: {tmplFollowupInvitePending, func(d FollowupData) string {
		return "Your invitation to " + d.Product + " is waiting"
	}},
	model.FollowupLimitReached: {tmplActivationLimitReached, func(d FollowupData) string {
		return d.Product + ": installation limit reached"
	}},
	model.NewsUpgrade: {tmplNewsUpgrade, func(d FollowupData) string {
		return "Get more from " + d.Product
	}},
	model.NewsWinback: {tmplNewsWinback, func(d FollowupData) string {
		return "What's new in " + d.Product
	}},
	model.NewsRelease: {tmplNewsRelease, func(d FollowupData) string {
		return d.Product + " " + d.Version + " is out"
	}},
}

// followupTemplates returns the default template of every follow-up
// kind, keyed like DefaultTemplates.
func followupTemplates() map[string]string {
	out := make(map[string]string, len(followupDefaults))
	for k, v := range followupDefaults {
		out[k] = v.tmpl
	}
	return out
}

// RenderFollowup builds a follow-up email and the extra headers it
// needs. The unsubscribe link and headers are added for news and
// reminder kinds; the List-Unsubscribe headers only on an https site,
// as RFC 8058 and the mail providers require.
func (s *EmailService) RenderFollowup(ctx context.Context, kind string, d FollowupData) (subject, body string, headers map[string]string, err error) {
	def, ok := followupDefaults[kind]
	if !ok {
		return "", "", nil, fmt.Errorf("unknown follow-up email %q", kind)
	}
	unsub := ""
	headers = map[string]string{}
	if d.Category != "" {
		tok, err := s.UnsubscribeToken(ctx, d.Email, d.ProductID, d.Category)
		if err != nil {
			return "", "", nil, err
		}
		if s.baseURL != "" {
			unsub = s.baseURL + "/email-preferences?t=" + url.QueryEscape(tok)
			if strings.HasPrefix(s.baseURL, "https://") {
				headers["List-Unsubscribe"] = "<" + s.baseURL + "/api/v1/email/unsubscribe?t=" + url.QueryEscape(tok) + ">"
				headers["List-Unsubscribe-Post"] = "List-Unsubscribe=One-Click"
			}
		}
	}
	data := s.templateData(map[string]any{
		"Product":        d.Product,
		"Plan":           d.Plan,
		"Days":           d.Days,
		"Version":        d.Version,
		"InvitedAt":      d.InvitedAt,
		"Inviter":        d.Inviter,
		"DownloadURL":    d.DownloadURL,
		"UnsubscribeURL": unsub,
	})
	body = s.renderEmail(kind, def.tmpl, data)
	return def.subject(d), body, headers, nil
}

// ─── Unsubscribe links ───

// SettingUnsubscribeKey holds the key that signs unsubscribe links. It
// is generated once and kept, separate from the login secret, so that
// rotating the login secret does not break links already in inboxes.
const SettingUnsubscribeKey = "email_unsubscribe_signing_key"

// unsubscribeKey returns the signing key, creating it the first time.
// Two replicas creating it at once settle on whichever was stored
// first.
func (s *EmailService) unsubscribeKey(ctx context.Context) ([]byte, error) {
	if s.store == nil {
		return nil, errors.New("unsubscribe links need the store")
	}
	v, err := s.store.GetSetting(ctx, SettingUnsubscribeKey)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && v == "") {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		if _, err := s.store.DB.NewRaw("INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT (key) DO NOTHING",
			SettingUnsubscribeKey, hex.EncodeToString(b)).Exec(ctx); err != nil {
			return nil, err
		}
		v, err = s.store.GetSetting(ctx, SettingUnsubscribeKey)
	}
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(v)
	if err != nil || len(key) < 16 {
		return nil, errors.New("unsubscribe signing key is unreadable")
	}
	return key, nil
}

// UnsubscribeToken signs (email, product, category). The token never
// expires: an unsubscribe link has to keep working long after the mail
// was sent.
func (s *EmailService) UnsubscribeToken(ctx context.Context, email, productID, category string) (string, error) {
	key, err := s.unsubscribeKey(ctx)
	if err != nil {
		return "", err
	}
	payload := strings.ToLower(strings.TrimSpace(email)) + "\n" + productID + "\n" + category
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("keygate-unsubscribe-v1\n" + payload))
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(payload)) + "." + enc.EncodeToString(mac.Sum(nil)), nil
}

// ErrBadUnsubscribeToken is returned for a token that was not signed by
// this install or has been altered.
var ErrBadUnsubscribeToken = errors.New("this link is not valid")

// ParseUnsubscribeToken checks a token and returns what it names.
func (s *EmailService) ParseUnsubscribeToken(ctx context.Context, tok string) (email, productID, category string, err error) {
	p, sig, ok := strings.Cut(tok, ".")
	if !ok || len(tok) > 1024 {
		return "", "", "", ErrBadUnsubscribeToken
	}
	enc := base64.RawURLEncoding
	payload, err1 := enc.DecodeString(p)
	got, err2 := enc.DecodeString(sig)
	if err1 != nil || err2 != nil {
		return "", "", "", ErrBadUnsubscribeToken
	}
	key, err := s.unsubscribeKey(ctx)
	if err != nil {
		return "", "", "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("keygate-unsubscribe-v1\n"))
	mac.Write(payload)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return "", "", "", ErrBadUnsubscribeToken
	}
	parts := strings.Split(string(payload), "\n")
	if len(parts) != 3 || (parts[2] != model.EmailCategoryNews && parts[2] != model.EmailCategoryReminders) {
		return "", "", "", ErrBadUnsubscribeToken
	}
	return parts[0], parts[1], parts[2], nil
}

// ─── Default wording ───
//
// Help emails and the limit email stay factual. Each news and reminder
// email ends with a line that turns that kind of email off.

const followupStyle = `font-family: -apple-system, sans-serif; max-width: 600px; margin: 0 auto; padding: 20px;`

const unsubscribeLine = `{{if .UnsubscribeURL}}<p style="font-size: 12px; color: #999; margin-top: 32px;">Don't want these emails? <a href="{{.UnsubscribeURL}}">Turn them off</a>.</p>{{end}}`

const tmplFollowupNotInstalled = `<!DOCTYPE html>
<html><body style="` + followupStyle + `">
<h2 style="color: #111;">Need a hand getting started?</h2>
<p>Your <strong>{{.Product}}</strong> licence ({{.Plan}}) was issued {{.Days}} days ago, but it hasn't been installed yet.</p>
{{if .DownloadURL}}<p style="margin: 24px 0;"><a href="{{.DownloadURL}}" style="display: inline-block; padding: 10px 20px; background: #2563eb; color: white; text-decoration: none; border-radius: 6px;">Download {{.Product}}</a></p>{{end}}
<p>Your licence key is in the email we sent when the licence was issued{{if .PortalURL}}, and in <a href="{{.PortalURL}}">your account</a>{{end}}. If something is stopping you, just reply to this email.</p>
` + unsubscribeLine + `
</body></html>`

const tmplFollowupWentQuiet = `<!DOCTYPE html>
<html><body style="` + followupStyle + `">
<h2 style="color: #111;">Is everything working?</h2>
<p>None of your <strong>{{.Product}}</strong> installations has checked in for {{.Days}} days.</p>
<p>If you've stopped using it, there's nothing you need to do. If it should still be running, it may have lost its connection or its licence; {{if .PortalURL}}<a href="{{.PortalURL}}">your account</a> shows your installations, and {{end}}you can reply to this email for help.</p>
` + unsubscribeLine + `
</body></html>`

const tmplFollowupInvitePending = `<!DOCTYPE html>
<html><body style="` + followupStyle + `">
<h2 style="color: #111;">Your invitation is waiting</h2>
<p><strong>{{.Inviter}}</strong> invited you to join <strong>{{.Product}}</strong> on {{.InvitedAt}}.</p>
<p>Look for the email titled "You've Been Invited" and use the link in it to accept. The link expires 7 days after the invitation was sent; if you can't find it, ask {{.Inviter}} to send it again.</p>
` + unsubscribeLine + `
</body></html>`

const tmplActivationLimitReached = `<!DOCTYPE html>
<html><body style="` + followupStyle + `">
<h2 style="color: #d97706;">Installation limit reached</h2>
<p>An installation of <strong>{{.Product}}</strong> was just refused because your {{.Plan}} licence is already in use on as many devices as it allows.</p>
<p>To install it on this device, remove one you no longer use{{if .PortalURL}} in <a href="{{.PortalURL}}">your account</a>{{end}}, or upgrade your plan.</p>
<p style="font-size: 12px; color: #999;">If that wasn't you, someone else may have your licence key. Reply to this email and we'll help.</p>
</body></html>`

const tmplNewsUpgrade = `<!DOCTYPE html>
<html><body style="` + followupStyle + `">
<h2 style="color: #111;">Get more from {{.Product}}</h2>
<p>You've been using <strong>{{.Product}}</strong> on the {{.Plan}} plan for {{.Days}} days. Thanks for giving it a go.</p>
<p>Our paid plans add more installations, more features and priority help.{{if .PortalURL}} See them in <a href="{{.PortalURL}}">your account</a>.{{end}}</p>
` + unsubscribeLine + `
</body></html>`

const tmplNewsWinback = `<!DOCTYPE html>
<html><body style="` + followupStyle + `">
<h2 style="color: #111;">A lot has changed in {{.Product}}</h2>
<p>Your {{.Product}} licence ended {{.Days}} days ago. We've kept improving it since, and we'd be glad to have you back.</p>
{{if .PortalURL}}<p><a href="{{.PortalURL}}">See the current plans</a></p>{{end}}
` + unsubscribeLine + `
</body></html>`

const tmplNewsRelease = `<!DOCTYPE html>
<html><body style="` + followupStyle + `">
<h2 style="color: #111;">{{.Product}} {{.Version}} is out</h2>
<p>A new version of <strong>{{.Product}}</strong> is available.</p>
{{if .DownloadURL}}<p style="margin: 24px 0;"><a href="{{.DownloadURL}}" style="display: inline-block; padding: 10px 20px; background: #2563eb; color: white; text-decoration: none; border-radius: 6px;">Get {{.Version}}</a></p>{{end}}
` + unsubscribeLine + `
</body></html>`
