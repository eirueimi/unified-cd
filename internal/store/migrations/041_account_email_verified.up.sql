-- Records whether the IdP reported the stored e-mail as verified
-- (email_verified present and true at the last login). Case-insensitive
-- e-mail matching of userMap and permissions users keys applies only when it
-- is true. Existing rows and rows written by replicas that predate this column
-- get false, which matches the e-mail exactly (the safe direction) until the
-- person logs in again.
ALTER TABLE public.accounts
    ADD COLUMN email_verified boolean NOT NULL DEFAULT false;
