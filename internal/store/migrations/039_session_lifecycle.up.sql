-- Web session lifecycle: every session gets an absolute deadline that no IdP
-- refresh can extend (login time + oidc.sessionMaxLifetime), and a claim
-- timestamp so that only one replica at a time refreshes a session at the IdP.
-- Existing sessions get created_at + 7 days (the default sessionMaxLifetime).
ALTER TABLE public.sessions
    ADD COLUMN absolute_expires_at timestamp with time zone,
    ADD COLUMN refresh_claimed_at timestamp with time zone;

UPDATE public.sessions SET absolute_expires_at = created_at + interval '7 days';

-- The default keeps a replica that predates this migration (its INSERT names no
-- absolute_expires_at) able to create sessions during a rolling upgrade.
ALTER TABLE public.sessions
    ALTER COLUMN absolute_expires_at SET DEFAULT now() + interval '7 days',
    ALTER COLUMN absolute_expires_at SET NOT NULL;
