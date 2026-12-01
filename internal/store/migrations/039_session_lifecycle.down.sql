ALTER TABLE public.sessions
    DROP COLUMN IF EXISTS absolute_expires_at,
    DROP COLUMN IF EXISTS last_verified_at,
    DROP COLUMN IF EXISTS refresh_claimed_at;
