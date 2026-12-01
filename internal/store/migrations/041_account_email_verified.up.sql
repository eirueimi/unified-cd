-- Records whether the IdP reported the stored e-mail as verified
-- (email_verified present and true at the last login). Case-insensitive
-- e-mail matching of userMap and permissions users keys applies only when it
-- is true. Existing rows, and rows INSERTed by replicas that predate this
-- column, get false (exact matching) until the person logs in again. An UPDATE
-- by an old replica (a login of an existing account) changes the e-mail but
-- leaves this flag alone, so during a rolling upgrade a stale true can sit next
-- to a new e-mail until the next login on an upgraded replica.
ALTER TABLE public.accounts
    ADD COLUMN email_verified boolean NOT NULL DEFAULT false;
