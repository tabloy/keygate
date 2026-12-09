## Device-bound trials

Two settings on a desktop or hybrid product (Admin → Products → edit):

- **One per device.** A device gets one trial of the product. It is used when
  a trial license is first activated or checked out (floating) on it, whichever
  way that free trial license was issued (email sign-up, keyless, or by an
  admin). Another
  trial license on the same device is refused with `409 TRIAL_ALREADY_USED`.
  The limit counts uses from when the setting is turned on: trials already
  running on a device are not counted. Email sign-up itself is unchanged: the trial starts when the
  license is issued. Paid licenses, and trials Stripe bills (card taken up
  front), are not affected.
- **One per device, no sign-up needed.** The app can also start a trial with no
  account:

```http
POST /api/v1/trial/start
Content-Type: application/json

{"plan_id":"<trial plan ID>","identifier":"<device identifier>"}
```

The response is the same as `POST /api/v1/license/activate`, plus
`trial_expires_at`. Calling it again from the same device returns the same
trial and end date, so the app can call it at every start. After the trial
ends, or when the device's trial went to an email license, it answers
`409 TRIAL_ALREADY_USED`; an anonymous request never returns someone's
license. Requests are rate limited per IP address.

The app never holds the license key, so this endpoint is also how it renews its
token, and the `/license/*` endpoints that take a key (verify, deactivate,
entitlements, usage, downloads) are not available to it: read features from the
token. If the product's update feeds require a license key, a keyless trial
gets no updates.

The plan must be an active, free, non-floating trial plan for at least one
device, with self sign-up turned on (so plans kept for admin-issued trials are never handed out), and no
update period or fallback plan. A new keyless trial sends `license.created`
(with `signup_source: keyless_trial`) and `license.activated`. A keyless trial ends on its end date; it never
moves to a fallback plan, since its holder has no key to keep using it with. These
conditions, and the product's trial setting, decide new trials only: a running
one carries on until its end date even if the plan or the setting changes. A keyless trial, in any status, is never put on a floating
plan, by editing its plan (`409 HAS_KEYLESS_TRIALS`) or moving it to another one
(`409 KEYLESS_TRIAL`), since its app has no key to check out with.

### The device identifier

The check is only as good as the identifier the app sends. Compute it from the
machine at every start (for example the system's machine ID or board UUID),
and do not generate a random ID and save it to disk: a reinstall, a copied
folder or a cloned machine would then carry or reset it. Some virtual machine
and container images share hardware IDs; products where that matters can use
floating licenses instead.

### Buying after a trial

A keyless trial has no owner, so it is not upgraded in place. The customer buys
a plan as usual, receives a license key, and the app activates it; the trial
license simply runs out.

### History and resets

In the admin panel, **Products → Trial history** (on a product with the
limit on) lists the devices that used their trial and resets one, found by the
identifier its app sends. Through the API,
`GET /api/v1/admin/products/{id}/trial-claims` lists the history
(`?identifier=` finds one device) and
`POST /api/v1/admin/products/{id}/trial-claims/{claim_id}/reset` frees a
device's trial (for a replaced machine, or for testing). A reset does
not change the license that held the trial, and is recorded in the audit log.
The ledger keeps a hash of the
product and identifier, not the identifier itself; deleting the product deletes
its history.
