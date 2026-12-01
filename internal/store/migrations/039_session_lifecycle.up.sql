-- Web session lifecycle. Every session gets:
--   absolute_expires_at: a deadline no activity or refresh can extend
--     (login time + oidc.sessionMaxLifetime);
--   last_verified_at: when the IdP last vouched for the session (login or the
--     last successful refresh); a session is never valid more than 24h past it;
--   refresh_claimed_at: lets one replica at a time re-check the session at the IdP.
-- Existing sessions get absolute_expires_at = created_at + 7 days (the default
-- sessionMaxLifetime) and last_verified_at = expires_at - 24h, which is the
-- login or last refresh time under the old rule (idle expiry = that + 24h),
-- clamped to between created_at and now.
ALTER TABLE public.sessions
    ADD COLUMN absolute_expires_at timestamp with time zone,
    ADD COLUMN last_verified_at timestamp with time zone,
    ADD COLUMN refresh_claimed_at timestamp with time zone;

UPDATE public.sessions SET
    absolute_expires_at = created_at + interval '7 days',
    last_verified_at = GREATEST(created_at, LEAST(expires_at - interval '24 hours', now()));

-- The defaults keep a replica that predates this migration (its INSERT names
-- neither column) able to create sessions during a rolling upgrade; such a
-- session gets a 7-day absolute deadline whatever oidc.sessionMaxLifetime says.
ALTER TABLE public.sessions
    ALTER COLUMN absolute_expires_at SET DEFAULT now() + interval '7 days',
    ALTER COLUMN absolute_expires_at SET NOT NULL,
    ALTER COLUMN last_verified_at SET DEFAULT now(),
    ALTER COLUMN last_verified_at SET NOT NULL;
