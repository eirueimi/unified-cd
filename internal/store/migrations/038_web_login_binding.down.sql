ALTER TABLE public.oidc_states
    DROP COLUMN IF EXISTS pkce_verifier,
    DROP COLUMN IF EXISTS web_binding_hash;
