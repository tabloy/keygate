## Device-bound trials

Set a stable `TRIAL_DEVICE_SECRET` of at least 32 characters on every Keygate
replica before enabling device trials. Keep it with your deployment secrets and
back it up. Changing it changes device fingerprints and can reopen eligibility.

In the admin product settings, enable **Limit trials to one per device** for a
desktop or hybrid product. Existing email signup behavior applies while this
setting is off. Enable **Allow keyless trials** to also accept:

```http
POST /api/v1/trial/start
Content-Type: application/json

{"plan_id":"<active trial plan ID>","identifier":"<stable device identifier>"}
```

A successful keyless response includes a signed token and `trial_expires_at`.
Call the same endpoint to restore access on the same device. The identifier
must be stable across reinstalls and shared by every onboarding flow in your
app. Anonymous restore only returns tokens for anonymous trials. Email
customers activate with their emailed license key instead.

With device enforcement enabled, email verification issues a pending license.
The app calls `POST /api/v1/license/activate` with the key and device identifier.
Keygate checks product-wide eligibility and starts the trial at that point.
Turning the policy off restores the old behavior for new email signups. Email
licenses issued as pending still require first activation. Both paths use
the same trial history and the plan's daily signup cap. A cap
only counts successful first activations and keyless starts.

Admins can inspect a product's trial history with
`GET /api/v1/admin/products/{id}/trial-claims` and reset a claim with
`POST /api/v1/admin/products/{id}/trial-claims/{claim_id}/reset`. A reset is
recorded on the old claim and revokes the linked license if it is still
trialing. Previously issued offline tokens remain subject to their signed
expiry. Deleting a license alone preserves its claim.

The ledger stores a product-scoped HMAC for fraud prevention. Treat that value
as pseudonymous data. Claims stay with the product so deleting an individual
license does not reopen eligibility. Deleting the product deletes its trial
history.
