package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	stripe "github.com/stripe/stripe-go/v82"
	"github.com/stripe/stripe-go/v82/billing/meterevent"

	"github.com/tabloy/keygate/internal/model"
	"github.com/tabloy/keygate/internal/store"
)

// MeteredBillingSyncer drains the metered_events event log to
// Stripe's Billing Meter API.
//
// One row per RecordUsage call becomes one Stripe meter event. The
// row's identifier doubles as the Stripe event identifier so
// Stripe's own 24h-rolling dedup absorbs retries — we can call as
// many times as we want without overshooting the customer's bill.
//
// Persistent failures stick: attempts increments + last_error
// captures the reason. After MaxAttempts we leave the row stuck
// (visible in admin UI) rather than silently dropping it; operators
// decide whether to ack or fix the underlying configuration.
type MeteredBillingSyncer struct {
	store  *store.Store
	logger *slog.Logger
	// dispatch is the function that actually talks to Stripe. Real
	// callers wire stripeMeterEventDispatch; tests inject a fake to
	// assert request shape without hitting the network.
	dispatch    meterEventDispatcher
	maxAttempts int
	// wait pauses a pass for d, false if ctx ended first; nil waits on a
	// timer. Tests set it so as not to sleep.
	wait func(ctx context.Context, d time.Duration) bool
}

// meteredAccountLimitWaits is how many times in a row, with no push
// Stripe took between, a pass waits out a 429 on the whole account, 1s,
// 2s then 4s, before it ends: Stripe's limits are per second, so a burst
// that hits one need not stop the queue for the minutes until the next
// pass, but a limit that holds ends it.
const meteredAccountLimitWaits = 3

// waitOutAccountLimit waits after the pass's waited-th 429 on the whole
// account, and reports whether the pass goes on.
func (m *MeteredBillingSyncer) waitOutAccountLimit(ctx context.Context, waited *int) bool {
	if *waited >= meteredAccountLimitWaits {
		m.logger.Warn("metered: Stripe is still rate limiting the account; ending this pass")
		return false
	}
	d := time.Second << *waited
	*waited++
	m.logger.Warn("metered: Stripe is rate limiting the account; waiting", "wait", d)
	return m.sleep(ctx, d)
}

// sleep waits d, and reports false if ctx ended first.
func (m *MeteredBillingSyncer) sleep(ctx context.Context, d time.Duration) bool {
	if m.wait != nil {
		return m.wait(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// meterEventDispatcher is the seam between the sync engine and the
// Stripe SDK. Keeping it as a function value (rather than a global
// stripe.Client) makes the syncer testable end-to-end without
// requiring a live Stripe key.
type meterEventDispatcher func(ctx context.Context, in stripeMeterEvent) (externalID string, err error)

// stripeMeterEvent carries everything the dispatcher needs to push
// one meter event. customer_id is required; Stripe rejects events
// that can't be mapped to a subscription.
type stripeMeterEvent struct {
	EventName      string
	CustomerID     string
	Quantity       int64
	Identifier     string
	Timestamp      time.Time
	IdempotencyKey string
}

// meteredIdempotencyKey is the idempotency key a row is sent with (see
// model.MeteredBilling.IdempotencyGen).
func meteredIdempotencyKey(row *model.MeteredBilling) string {
	if row.IdempotencyGen == 0 {
		return row.Identifier
	}
	return row.Identifier + "-" + strconv.Itoa(row.IdempotencyGen)
}

// possiblySentSince is when a row marked possibly sent may first have
// reached Stripe: its mark, but no earlier than the row itself. Rows
// from before the 20261204 migration are marked 'epoch', which counts
// from created_at.
func possiblySentSince(row *model.MeteredBilling) time.Time {
	if row.UnknownSince.Before(row.CreatedAt) {
		return row.CreatedAt
	}
	return *row.UnknownSince
}

// The rollback of 20261204_metered_retry_schedule holds rows at this
// ceiling too: change both together.
const defaultMeteredMaxAttempts = 8

// NewMeteredBillingSyncer wires the production Stripe dispatcher.
// The Stripe-go SDK reads its API key from stripe.Key; main.go
// initialises that during config load.
func NewMeteredBillingSyncer(s *store.Store, logger *slog.Logger) *MeteredBillingSyncer {
	return &MeteredBillingSyncer{
		store:       s,
		logger:      logger,
		dispatch:    stripeMeterEventDispatch,
		maxAttempts: defaultMeteredMaxAttempts,
	}
}

// meterEventBackend is the Stripe backend meter events are sent with: the
// SDK's own retries are off. One that went out and lost its answer, then
// came back with a 429 or a refusal, would read as an event Stripe never
// got, and the row would lose its possibly-sent mark. The syncer retries
// by itself, one request at a time, so each failure it sees is that of
// the request it made.
var meterEventBackend = sync.OnceValue(func() stripe.Backend { return newMeterEventBackend(nil) })

// newMeterEventBackend builds that backend, against url (nil: Stripe's).
// Its client keeps the SDK's timeout and records each answer's status
// (see lastAnswer).
func newMeterEventBackend(url *string) stripe.Backend {
	return stripe.GetBackendWithConfig(stripe.APIBackend, &stripe.BackendConfig{
		URL:               url,
		MaxNetworkRetries: stripe.Int64(0),
		HTTPClient:        &http.Client{Timeout: 80 * time.Second, Transport: answerRecorder{http.DefaultTransport}},
	})
}

// lastAnswer is the status and headers of the last answer a request made
// under a context got, for an answer the SDK could not read (a 429 whose
// body is empty or not JSON comes back as a plain error; see
// unreadableAnswer).
type lastAnswer struct {
	mu     sync.Mutex
	status int
	header http.Header
}

type lastAnswerKey struct{}

type answerRecorder struct{ base http.RoundTripper }

func (t answerRecorder) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(r)
	if a, ok := r.Context().Value(lastAnswerKey{}).(*lastAnswer); ok && res != nil {
		a.mu.Lock()
		a.status, a.header = res.StatusCode, res.Header.Clone()
		a.mu.Unlock()
	}
	return res, err
}

// unreadableAnswer is err as the Stripe error its status says, for an
// answer the SDK could not read (an empty, cut short or non-JSON body
// comes back as a plain error): a 429, whose Stripe-Rate-Limited-Reason
// says how far the limit goes (see rateLimited); a 401, 402 or 403, the
// account refused and the event not recorded (see accountRefused); or a
// 5xx, which Stripe may keep for the key and replay (see serverError).
// Any other status, whose meaning would rest on a body not read, or an
// answer the SDK read, leaves err as it is. A try net/http made again
// is still judged on the connections (see stripeMeterEventDispatch).
func unreadableAnswer(err error, a *lastAnswer) error {
	var se *stripe.Error
	if errors.As(err, &se) {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.status == http.StatusTooManyRequests, a.status >= 500:
	case a.status == http.StatusUnauthorized, a.status == http.StatusPaymentRequired, a.status == http.StatusForbidden:
	default:
		return err
	}
	read := &stripe.Error{HTTPStatusCode: a.status, Msg: fmt.Sprintf("answer %d unreadable: %v", a.status, err)}
	read.SetLastResponse(&stripe.APIResponse{StatusCode: a.status, Header: a.header})
	return read
}

// stripeMeterEventDispatch posts one meter event to Stripe. It is
// the only place this package talks to the network.
//
// Stripe-side semantics:
//   - identifier dedupes over a rolling 24h window. The idempotency
//     key starts as the identifier, so a second call within it gets the
//     first call's answer back; Stripe replays a 500 too, so after one
//     the row moves to a new key (see meteredIdempotencyKey).
//   - payload.value is a string (Stripe API quirk).
//   - timestamp must be within the past 35d or up to 5min ahead.
func stripeMeterEventDispatch(ctx context.Context, in stripeMeterEvent) (string, error) {
	params := &stripe.BillingMeterEventParams{
		EventName:  stripe.String(in.EventName),
		Identifier: stripe.String(in.Identifier),
		Timestamp:  stripe.Int64(in.Timestamp.Unix()),
		Payload: map[string]string{
			"stripe_customer_id": in.CustomerID,
			"value":              strconv.FormatInt(in.Quantity, 10),
		},
	}
	// A resend of a push whose answer was lost, with the same key, gets
	// that answer back (Stripe keeps it for at least 24 hours, as long as
	// it dedupes the identifier), rather than an error for an identifier
	// already taken. See meteredIdempotencyKey.
	params.SetIdempotencyKey(in.IdempotencyKey)
	ctx, connections := traceConnections(ctx)
	answer := &lastAnswer{}
	params.Context = context.WithValue(ctx, lastAnswerKey{}, answer)
	ev, err := meterevent.Client{B: meterEventBackend(), Key: stripe.Key}.New(params)
	if err != nil {
		err = unreadableAnswer(err, answer)
		switch n := connections(); {
		case n == 0:
			return "", &notSentError{err}
		case n > 1:
			// net/http sent it again: the answer is the last
			// request's, and an earlier one may have landed.
			return "", &unknownOutcomeError{err: fmt.Errorf("sent %d times by net/http: %w", n, err), newKey: serverError(err)}
		}
		return "", err
	}
	if ev == nil {
		return "", nil
	}
	return ev.Identifier, nil
}

// traceConnections counts the connections requests made under ctx got.
// net/http may itself send a request again (a reused connection dropped
// before the answer), so the answer to one call may be that of its
// second request: only a call whose request got one connection, once,
// was answered for the request that went out. None: nothing went out.
func traceConnections(ctx context.Context) (_ context.Context, connections func() int32) {
	var n atomic.Int32
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { n.Add(1) }}
	return httptrace.WithClientTrace(ctx, trace), n.Load
}

// notSentError is a push that failed before any request reached a
// connection (the name not resolved, the connection refused): Stripe
// has not got it.
type notSentError struct{ err error }

func (e *notSentError) Error() string { return e.err.Error() }
func (e *notSentError) Unwrap() error { return e.err }

// errThrottledThisPass is a row left for the next pass without a
// request: Stripe limited its customer and meter earlier in this one.
var errThrottledThisPass = errors.New("customer and meter rate limited in this pass")

// meteredStripeMaxAge is how old a meter event Stripe still takes: its
// timestamp must be within the past 35 days.
const meteredStripeMaxAge = 35 * 24 * time.Hour

// meteredClockSkew is how far past meteredStripeMaxAge, by this server's
// clock, a row is still sent for Stripe to judge: a clock ahead of
// Stripe's must not stop a row Stripe would still take. Stripe counts the
// 35 days to the second (in test mode it refused a timestamp older than
// exactly 35 × 24 hours), so an hour covers the clock. One it refuses as
// too old is a refusal like any other.
const meteredClockSkew = time.Hour

// meteredFailuresEndPass is how many pushes failing in a row end a sync
// pass (see TryRunOnce).
const meteredFailuresEndPass = 10

// meteredUnknownResendWindow is how long after a push with an unknown
// outcome the row is still sent again automatically. Stripe dedupes a
// meter event's identifier for at least 24 hours, so a resend within
// that window cannot be billed twice even if the first push landed; one
// after it could. The hour short of 24 covers clock skew and the
// backoff landing a retry late.
const meteredUnknownResendWindow = 23 * time.Hour

// resendDeadline is when a row that may be in Stripe stops being sent
// again (see meteredUnknownResendWindow).
func resendDeadline(row *model.MeteredBilling) time.Time {
	return possiblySentSince(row).Add(meteredUnknownResendWindow)
}

// errResendWindowPassed is a row that may be in Stripe not sent: its
// resend window closed before the push went.
var errResendWindowPassed = errors.New("resend window passed before the push")

// stopNotResent stops a row that may be in Stripe once its resend window
// has closed, for someone to check there.
func (m *MeteredBillingSyncer) stopNotResent(ctx context.Context, row *model.MeteredBilling) {
	m.logger.Error("metered: usage not resent; Stripe may have recorded it, check there before sending it again",
		"id", row.ID, "license_id", row.LicenseID, "feature", row.Feature,
		"identifier", row.Identifier, "unknown_since", possiblySentSince(row))
	_ = m.store.StopMetered(ctx, row.ID,
		"not resent: an earlier push had no clear answer and Stripe dedupes it for 24 hours only; check whether Stripe recorded "+row.Identifier+"; last error: "+row.LastError,
		m.maxAttempts)
}

// meteredLastRetryMargin is how long before the resend window closes a
// possibly-sent row waiting out a failure is due again at the latest:
// the sync interval, so a pass still meets it inside the window.
const meteredLastRetryMargin = 5 * time.Minute

// RunOnce drains every pending event, `limit` at a time. Returns the number
// of rows that were actually pushed to Stripe (excludes sentinel-
// drained rows like missing customer / cleared event_name / legacy
// no-identifier). Errors are logged + recorded per-row, never
// propagated — a poison-pill row should not block the rest of the
// queue.
//
// One pass runs at a time across replicas (see store.TryMeteredSyncLock):
// a pass that finds another running returns 0 and leaves the rows to it.
func (m *MeteredBillingSyncer) RunOnce(ctx context.Context, limit int) (pushed int) {
	pushed, _, _ = m.TryRunOnce(ctx, limit)
	return pushed
}

// TryRunOnce is RunOnce, and says whether the pass ran: ran is false
// when another pass held the lock. err is the lock not being taken at
// all (the database unreachable, say), which is not another pass.
func (m *MeteredBillingSyncer) TryRunOnce(ctx context.Context, limit int) (pushed int, ran bool, err error) {
	return m.tryRun(ctx, limit, false)
}

// TryRunNow is TryRunOnce for an admin who fixed what kept rows failing
// (the meter, the key): rows still waiting out a failure are sent now
// too. Everything else holds as in any pass: the attempts ceiling, and a
// row that may be in Stripe resent only within the resend window.
func (m *MeteredBillingSyncer) TryRunNow(ctx context.Context, limit int) (pushed int, ran bool, err error) {
	return m.tryRun(ctx, limit, true)
}

func (m *MeteredBillingSyncer) tryRun(ctx context.Context, limit int, notDueToo bool) (pushed int, ran bool, err error) {
	if limit <= 0 {
		limit = 100
	}
	release, ok, err := m.store.TryMeteredSyncLock(ctx)
	if err != nil {
		m.logger.Error("metered: sync lock failed", "error", err)
		return 0, false, err
	}
	if !ok {
		m.logger.Debug("metered: another replica is syncing; skipping this pass")
		return 0, false, nil
	}
	defer release()
	ran = true
	// The whole queue, limit rows at a time: one batch a pass let a
	// product recording more than a batch an interval fall behind for
	// good, and usage that reaches Stripe after its invoice is finalized
	// is never billed. Each row is tried once a pass (see
	// ListUnsyncedMeteredAfter).
	//
	// A row that fails waits before it is sent again (next_attempt_at),
	// so the queue goes on past it, oldest due rows first, and how the
	// wait and the end of retrying are decided depends on what Stripe
	// knows of the row (#232):
	//
	//   - refused for the row itself: one of its attempts is spent, and
	//     the wait doubles from 5 minutes up to an hour;
	//   - not got for certain (the account refused, the key, the rate
	//     limit, or Stripe never asked): nothing is spent, so an outage
	//     cannot use up the rows' attempts; retried every 5 minutes, until
	//     Stripe refuses it as more than 35 days old;
	//   - may have been got (no answer, a 5xx, or taken but not marked
	//     here): nothing is spent, and it is resent only within
	//     meteredUnknownResendWindow of the first such push, while Stripe
	//     still dedupes it. After that it is stopped and logged for
	//     someone to check in Stripe, rather than risk billing it twice.
	//
	// "The first such push" is written before the push goes (see
	// syncOne) and cleared only once Stripe is known not to have it, so
	// a process that dies, or a request cancelled, between Stripe taking
	// the event and the answer being written leaves the row counted as
	// possibly sent, never as fresh.
	//
	// A run of failures in a row ends the pass: Stripe unreachable makes
	// every push fail slowly (the client's own retries), and a pass that
	// went on through a backlog of thousands would hold the lock, and an
	// admin's request, for hours. What is left goes with the next pass.
	// Only Stripe failing as a whole counts (no answer, 5xx, the key
	// refused): a row Stripe refuses on its own merits is skipped, or a
	// run of one customer's refused rows at the head of the queue would
	// hold every other customer's usage back each pass until their
	// retries ran out. A 429 goes by the reason Stripe gives: a limit on
	// one customer and meter leaves that destination's other rows for
	// the next pass and the pass goes on; a limit on the whole account
	// (or no reason given) is waited out a few times, briefly, then ends
	// the pass (see meteredAccountLimitWaits).
	var last *model.MeteredBilling
	throttled := map[string]bool{}
	failedInARow, accountWaits := 0, 0
	for ctx.Err() == nil && failedInARow < meteredFailuresEndPass {
		rows, err := m.store.ListUnsyncedMeteredAfter(ctx, last, limit, m.maxAttempts, notDueToo)
		if err != nil {
			m.logger.Error("metered: list unsynced failed", "error", err)
			return pushed, true, err
		}
		for i := 0; i < len(rows); i++ {
			row := rows[i]
			if ctx.Err() != nil {
				// Cancelled: leave the rest as they are, due.
				return pushed, true, nil
			}
			if row.Attempts >= m.maxAttempts {
				// Hit the ceiling. Don't keep retrying forever; admin
				// inspection required. Skip silently — the row's
				// last_error already records the situation.
				continue
			}
			sent, err := m.syncOne(ctx, row, throttled)
			if errors.Is(err, errThrottledThisPass) {
				// Left due for the next pass, untouched.
				continue
			}
			if errors.Is(err, errResendWindowPassed) {
				// May be in Stripe, and its resend window has closed
				// (checked right before the push, see send). A row with
				// nowhere to go (no customer, no meter) is drained
				// before that, not stopped.
				m.stopNotResent(ctx, row)
				continue
			}
			if err != nil {
				m.logger.Warn("metered: push failed",
					"id", row.ID, "license_id", row.LicenseID,
					"feature", row.Feature, "attempts", row.Attempts,
					"error", err)
				// syncOne does not record a failure; this does, on a
				// context the caller cancelling cannot stop, since what
				// it writes decides whether the row may be sent again.
				// Stripe known not to have it: what syncOne wrote for
				// this push (the possibly-sent mark, a destination
				// looked up on the license) comes off, unless an
				// earlier push may have landed.
				var undo *model.MeteredBilling
				if row.UnknownSince == nil {
					undo = row
				}
				var refused *rowRefusedError
				var limited *rateLimitedError
				var unknown *unknownOutcomeError
				switch {
				case errors.As(err, &refused):
					// About this row alone: the next may well go through.
					m.persist(row, func(ctx context.Context) error {
						return m.store.RecordMeteredSyncFailure(ctx, row.ID, row.Attempts, err.Error(), undo)
					})
					continue
				case errors.As(err, &limited) && limited.wholeAccount:
					// Stripe did not take it, and the account's limit is
					// per second: after the wait this row is sent again,
					// not left until the next pass (the last row of a
					// manual sync would otherwise wait two passes). Not
					// sent is written first, so a process that stops
					// while waiting leaves it as that, not possibly sent.
					m.persist(row, func(ctx context.Context) error {
						return m.store.RecordMeteredNotSent(ctx, row.ID, err.Error(), undo, meteredUnknownResendWindow-meteredLastRetryMargin)
					})
					if m.waitOutAccountLimit(ctx, &accountWaits) {
						i--
						continue
					}
					failedInARow = meteredFailuresEndPass
				case errors.As(err, &limited):
					m.persist(row, func(ctx context.Context) error {
						return m.store.RecordMeteredNotSent(ctx, row.ID, err.Error(), undo, meteredUnknownResendWindow-meteredLastRetryMargin)
					})
					// This customer and meter alone: syncOne leaves
					// their other rows for the next pass.
					continue
				case errors.As(err, &unknown):
					m.persist(row, func(ctx context.Context) error {
						return m.store.RecordMeteredUnknown(ctx, row.ID, err.Error(), unknown.newKey, row.IdempotencyGen, meteredUnknownResendWindow-meteredLastRetryMargin)
					})
					if unknown.accountLimited {
						if m.waitOutAccountLimit(ctx, &accountWaits) {
							continue
						}
						failedInARow = meteredFailuresEndPass
						break
					}
					if unknown.rowOnly {
						continue
					}
				default:
					m.persist(row, func(ctx context.Context) error {
						return m.store.RecordMeteredNotSent(ctx, row.ID, err.Error(), undo, meteredUnknownResendWindow-meteredLastRetryMargin)
					})
				}
				if failedInARow >= meteredFailuresEndPass {
					break
				}
				if failedInARow++; failedInARow >= meteredFailuresEndPass {
					m.logger.Warn("metered: pushes keep failing; ending this pass", "failed_in_a_row", failedInARow)
					break
				}
				continue
			}
			// Only a push Stripe took ends a run of failures, and a run
			// of account limits: a row drained without asking Stripe (no
			// customer, no meter) says nothing about whether it is back.
			if sent {
				failedInARow, accountWaits = 0, 0
				pushed++
			}
		}
		if len(rows) < limit {
			break
		}
		last = rows[len(rows)-1]
	}
	return pushed, true, nil
}

// syncOne pushes a single event. Returns (sent, err):
//
//   - sent=true,  err=nil  → row was pushed to Stripe + marked synced
//   - sent=false, err=nil  → row was sentinel-drained (no customer,
//     no event_name, legacy identifier-missing) — counted toward
//     queue progress but NOT toward "actually billed"
//   - sent=false, err!=nil → dispatcher / store failure; caller
//     handles attempts + last_error
//
// throttled holds the Stripe customers and meters that answered 429 in
// this pass: a row going to one is not sent (errThrottledThisPass), and
// a 429 adds its destination.
func (m *MeteredBillingSyncer) syncOne(ctx context.Context, row *model.MeteredBilling, throttled map[string]bool) (bool, error) {
	if row.Identifier == "" {
		// Legacy aggregate-style rows pre-migration; safer to skip
		// than to push without an idempotency key. Mark synced so
		// they stop blocking the queue.
		if err := m.store.MarkMeteredSynced(ctx, row.ID, "legacy_no_identifier"); err != nil {
			return false, fmt.Errorf("legacy skip mark: %w", err)
		}
		return false, nil
	}

	// The row goes to the meter and customer it was recorded against.
	// The license is read only for what the row lacks: rows queued
	// before the destination was kept with them, and usage recorded
	// before the license had a Stripe customer.
	eventName, customerID := row.StripeMeterEventName, row.StripeCustomerID
	if eventName == "" || customerID == "" {
		lic, err := m.store.FindLicenseByID(ctx, row.LicenseID)
		if err != nil {
			return false, fmt.Errorf("license lookup: %w", err)
		}
		if customerID == "" {
			customerID = lic.StripeCustomerID
		}
		if eventName == "" && lic.Plan != nil {
			for _, e := range lic.Plan.Entitlements {
				if e.Feature == row.Feature && e.StripeMeterEventName != "" {
					eventName = e.StripeMeterEventName
					break
				}
			}
		}
	}
	if customerID == "" {
		// Self-hosted / non-Stripe license — we shouldn't have
		// enqueued the event in the first place, but tolerate it:
		// nothing to push, mark synced to avoid log churn.
		if err := m.store.MarkMeteredSynced(ctx, row.ID, "no_stripe_customer"); err != nil {
			return false, err
		}
		return false, nil
	}
	if eventName == "" {
		// Only a row queued before the meter was kept with it, whose
		// entitlement no longer names one: there is nothing to push
		// to, so it is marked synced and the queue drains.
		if err := m.store.MarkMeteredSynced(ctx, row.ID, "no_event_name"); err != nil {
			return false, err
		}
		return false, nil
	}

	if age := time.Since(row.CreatedAt); row.UnknownSince == nil && age > meteredStripeMaxAge+meteredClockSkew {
		// Stripe takes no event this old: stopped here, not left to
		// be retried (behind a bad key, or the account throttled)
		// ahead of every younger row until Stripe refuses it itself.
		// Only a row never sent: one that may have been is still
		// pushed with its key inside the resend window, so an answer
		// Stripe kept from before the limit can be fetched, and is
		// stopped as possibly sent, not as never sent.
		m.logger.Error("metered: usage too old for Stripe to take; not sent",
			"id", row.ID, "license_id", row.LicenseID, "feature", row.Feature,
			"identifier", row.Identifier, "created_at", row.CreatedAt)
		wctx, cancel := writeContext(ctx)
		defer cancel()
		if err := m.store.StopMetered(wctx, row.ID,
			"not sent: recorded more than 35 days ago, older than Stripe takes a meter event; last error: "+row.LastError,
			m.maxAttempts); err != nil {
			return false, fmt.Errorf("stop expired: %w", err)
		}
		return false, nil
	}
	dest := customerID + "\x00" + eventName
	if throttled[dest] {
		return false, errThrottledThisPass
	}
	// Written before the push: if this process dies or the caller
	// cancels once Stripe has the event, the row must still read as
	// possibly sent (see TryRunOnce). Not written, not sent.
	if err := m.store.MarkMeteredSending(ctx, row.ID, eventName, customerID); err != nil {
		return false, fmt.Errorf("mark sending: %w", err)
	}
	event := stripeMeterEvent{
		EventName:  eventName,
		CustomerID: customerID,
		Quantity:   row.Quantity,
		Identifier: row.Identifier,
		Timestamp:  row.CreatedAt,

		IdempotencyKey: meteredIdempotencyKey(row),
	}
	externalID, err := m.send(ctx, row, event)
	if lockTimeout(err) && m.sleep(ctx, meteredLockTimeoutWait) {
		// Another request held the customer or meter for a moment:
		// Stripe recorded nothing, so the same event (same key and
		// identifier) is sent once more before the destination is left
		// for the next pass.
		externalID, err = m.send(ctx, row, event)
	}
	if errors.Is(err, errResendWindowPassed) {
		return false, err
	}
	if err != nil && identifierTaken(err, row.Identifier) {
		// Stripe has an event with this row's identifier already: an
		// earlier push of it landed (a try net/http made again, or one
		// whose answer was lost). That is the row recorded.
		m.logger.Info("metered: Stripe already has this usage; marking it synced",
			"id", row.ID, "identifier", row.Identifier)
		externalID, err = "", nil
	}
	if err != nil {
		var unknown *unknownOutcomeError
		if errors.As(err, &unknown) {
			// Possibly sent (an earlier try of this push went out), but
			// a 429 for the last try still says how far the limit goes.
			if reason, ok := rateLimited(err); ok {
				if reason == "resource-specific" {
					throttled[dest] = true
					unknown.rowOnly = true
				} else {
					unknown.accountLimited = true
				}
			}
			return false, err
		}
		if serverError(err) {
			// Answered, and the answer is kept for this key: the next
			// push goes with a new one, or it would get this again.
			return false, &unknownOutcomeError{err: classifyStripeError(err), newKey: true}
		}
		if idempotencyConflict(err) {
			// The key, so this row, was sent before (or is still being
			// handled): what that push came to is not known here. The
			// key stays, so its answer can still be fetched; about this
			// row alone.
			return false, &unknownOutcomeError{err: classifyStripeError(err), rowOnly: true}
		}
		if row.UnknownSince != nil && rowRefused(err) {
			// An earlier push may have landed, and a refusal now may be
			// Stripe's for an identifier it already has. About this row
			// alone, and the refusal is kept for the key.
			return false, &unknownOutcomeError{err: classifyStripeError(err), newKey: true, rowOnly: true}
		}
		if rowRefused(err) {
			return false, &rowRefusedError{classifyStripeError(err)}
		}
		if reason, ok := rateLimited(err); ok {
			if reason == "resource-specific" {
				throttled[dest] = true
			}
			return false, &rateLimitedError{err: classifyStripeError(err), wholeAccount: reason != "resource-specific"}
		}
		var notSent *notSentError
		if accountRefused(err) || errors.As(err, &notSent) {
			return false, classifyStripeError(err)
		}
		return false, &unknownOutcomeError{err: classifyStripeError(err)}
	}
	if externalID == "" {
		externalID = row.Identifier
	}
	wctx, cancel := writeContext(ctx)
	defer cancel()
	if err := m.store.MarkMeteredSynced(wctx, row.ID, externalID); err != nil {
		// Stripe has it: sending it again is safe only while Stripe
		// still dedupes it.
		return false, &unknownOutcomeError{err: fmt.Errorf("sent but not marked synced: %w", err)}
	}
	return true, nil
}

// send dispatches the row's event. A row that may be in Stripe already
// goes only before its resend deadline, checked here, right before each
// request (the row may have been read long before: a pass paused, a
// lock_timeout waited out), and set on the request, so one still going
// at the deadline is cut off rather than landing after it.
func (m *MeteredBillingSyncer) send(ctx context.Context, row *model.MeteredBilling, event stripeMeterEvent) (string, error) {
	if row.UnknownSince == nil {
		return m.dispatch(ctx, event)
	}
	deadline := resendDeadline(row)
	if !time.Now().Before(deadline) {
		return "", errResendWindowPassed
	}
	dctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	return m.dispatch(dctx, event)
}

// unknownOutcomeError is a push after which Stripe may hold the event
// even though it is not marked synced here: no answer, a 5xx, or the
// mark failing after Stripe took it. See meteredUnknownResendWindow.
//
// newKey: Stripe answered (a 5xx, or a refusal), which it replays for
// the key. rowOnly: the answer was about this row alone, so it does not
// count towards ending the pass. accountLimited: Stripe is rate
// limiting the account, as for rateLimitedError.
type unknownOutcomeError struct {
	err            error
	newKey         bool
	rowOnly        bool
	accountLimited bool
}

func (e *unknownOutcomeError) Error() string { return e.err.Error() }
func (e *unknownOutcomeError) Unwrap() error { return e.err }

// accountRefused reports whether Stripe answered err by refusing the
// account rather than the request, so it did not record the event: 401
// and 403 (the key), 402.
func accountRefused(err error) bool {
	var se *stripe.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.HTTPStatusCode {
	case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden:
		return true
	}
	return false
}

// rateLimited reports whether Stripe answered err with 429 (the event
// was not recorded), and the Stripe-Rate-Limited-Reason it gave:
// "resource-specific" is a limit on this customer and meter, as is a
// lock_timeout, which comes without a reason; the others
// (global-rate, endpoint-rate, global-concurrency, endpoint-concurrency)
// are the account's.
func rateLimited(err error) (reason string, ok bool) {
	var se *stripe.Error
	if !errors.As(err, &se) || se.HTTPStatusCode != http.StatusTooManyRequests {
		return "", false
	}
	if se.Code == stripe.ErrorCodeLockTimeout {
		// Another request held this object: about it alone, and Stripe
		// gives no Stripe-Rate-Limited-Reason for it.
		return "resource-specific", true
	}
	if se.LastResponse != nil {
		reason = se.LastResponse.Header.Get("Stripe-Rate-Limited-Reason")
	}
	return reason, true
}

// meteredLockTimeoutWait is how long a push Stripe answered with 429
// lock_timeout waits before it is sent once more.
const meteredLockTimeoutWait = 500 * time.Millisecond

// lockTimeout reports whether Stripe answered err with 429 lock_timeout
// itself (not after a try that went out without an answer).
func lockTimeout(err error) bool {
	var unknown *unknownOutcomeError
	if errors.As(err, &unknown) {
		return false
	}
	var se *stripe.Error
	return errors.As(err, &se) && se.HTTPStatusCode == http.StatusTooManyRequests && se.Code == stripe.ErrorCodeLockTimeout
}

// rateLimitedError is a push Stripe refused with 429. Not recorded, so
// nothing is spent. A limit on one customer and meter leaves that
// destination's other rows for the next pass; one on the whole account,
// or one Stripe gave no reason for, is waited out briefly, then ends the
// pass (see meteredAccountLimitWaits).
type rateLimitedError struct {
	err          error
	wholeAccount bool
}

func (e *rateLimitedError) Error() string { return e.err.Error() }
func (e *rateLimitedError) Unwrap() error { return e.err }

// persist writes what a push came to, trying again a few times: it is
// known only now, and a possibly-sent mark that should have come off
// stays on otherwise, so the row may stop being sent after
// meteredUnknownResendWindow though Stripe never got it. A write that
// still fails is logged.
func (m *MeteredBillingSyncer) persist(row *model.MeteredBilling, write func(context.Context) error) {
	var err error
	for i, wait := range []time.Duration{0, 200 * time.Millisecond, time.Second} {
		time.Sleep(wait)
		ctx, cancel := writeContext(context.Background())
		err = write(ctx)
		cancel()
		if err == nil {
			return
		}
		m.logger.Warn("metered: recording a push failed", "id", row.ID, "try", i+1, "error", err)
	}
	m.logger.Error("metered: could not record what a push came to; the row may be held back as possibly sent",
		"id", row.ID, "identifier", row.Identifier, "error", err)
}

// writeContext is for writing what a push came to: not cancelled with
// ctx (a caller that gave up must not leave the row unrecorded), but
// bounded, so a hung database does not hold the pass.
func writeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
}

// rowRefusedError is a push Stripe answered and refused for this row
// itself (a customer it does not know, a meter gone; see rowRefused).
// Unlike Stripe being unreachable, failing, throttling or refusing the
// account's key, it says nothing about the rows after it, so it does
// not count towards ending the pass (see meteredFailuresEndPass).
type rowRefusedError struct{ err error }

func (e *rowRefusedError) Error() string { return e.err.Error() }
func (e *rowRefusedError) Unwrap() error { return e.err }

// serverError reports whether Stripe answered err with a 5xx.
func serverError(err error) bool {
	var se *stripe.Error
	return errors.As(err, &se) && se.HTTPStatusCode >= 500
}

// identifierTaken reports whether Stripe refused the event because it
// already has one with identifier, which is unique to the row. Stripe
// answers that (seen in test mode, API 2025-08-27.basil) with a 400
// invalid_request_error and no code or param, only the message "An event
// already exists with identifier <identifier>.": that message, naming
// this row's identifier, is what is matched. The codes a unique field
// may come with instead, duplicate_meter_event, or resource_already_exists
// naming the identifier, count too. Nothing looser: any other refusal may
// be about this request.
func identifierTaken(err error, identifier string) bool {
	var se *stripe.Error
	if !errors.As(err, &se) {
		return false
	}
	if se.Code == "duplicate_meter_event" ||
		(se.Code == stripe.ErrorCodeResourceAlreadyExists && se.Param == "identifier") {
		return true
	}
	return se.HTTPStatusCode == http.StatusBadRequest && se.Type == stripe.ErrorTypeInvalidRequest &&
		identifier != "" && strings.Contains(se.Msg, "already exists with identifier "+identifier+".")
}

// idempotencyConflict reports whether Stripe refused err over the
// idempotency key: in use by a request still running (by its type or
// its code, idempotency_key_in_use, whichever comes), or used before
// with other parameters (a legacy row whose destination is read from its
// license, which changed). Either way a request with this row's
// identifier reached Stripe before.
func idempotencyConflict(err error) bool {
	var se *stripe.Error
	return errors.As(err, &se) && (se.Type == stripe.ErrorTypeIdempotency || se.Code == stripe.ErrorCodeIdempotencyKeyInUse)
}

// rowRefused reports whether Stripe answered err as about this request
// alone: 400 (a parameter it rejects, such as a customer it does not
// know), 404, 409 or 422. Everything else is about the account or the
// service and holds for every row: 401 and 403 (the key missing,
// revoked, rotated or short of a permission), 402, 429, 5xx, and no
// answer at all.
func rowRefused(err error) bool {
	var se *stripe.Error
	if !errors.As(err, &se) {
		return false
	}
	switch se.HTTPStatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity:
		return true
	}
	return false
}

// classifyStripeError keeps the error message compact for the
// last_error column. Stripe's raw errors can be multi-line JSON;
// we drop everything past the first line so the admin UI doesn't
// have to render wrapped paragraphs.
func classifyStripeError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = msg[:i]
	}
	return fmt.Errorf("stripe: %s", msg)
}

// StartSyncLoop runs RunOnce on a fixed interval. interval should
// be in minutes-scale; sub-minute polling burns Stripe rate budget
// for no real benefit (Stripe aggregates server-side anyway).
func (m *MeteredBillingSyncer) StartSyncLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	// Initial drain on boot — picks up anything queued during the
	// last shutdown window.
	m.RunOnce(ctx, 200)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.RunOnce(ctx, 200)
		}
	}
}
