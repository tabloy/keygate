-- Where Stripe Checkout sends a buyer who backs out of a plan's /pay
-- link. Empty means the server default ({BASE_URL}/portal).
ALTER TABLE plans ADD COLUMN IF NOT EXISTS cancel_url TEXT NOT NULL DEFAULT '';
