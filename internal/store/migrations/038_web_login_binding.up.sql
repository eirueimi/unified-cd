-- Web login hardening: the OIDC state of a browser login remembers the SHA-256
-- of a nonce that was also set as a cookie in the browser that started the
-- login (the callback must present it), and the PKCE code verifier whose S256
-- challenge was sent to the IdP. Both are empty for CLI login states.
ALTER TABLE public.oidc_states
    ADD COLUMN web_binding_hash text NOT NULL DEFAULT '',
    ADD COLUMN pkce_verifier text NOT NULL DEFAULT '';
