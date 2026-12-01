-- Records which cookie name a web session was issued under. Sessions created by
-- code that predates the __Host-ucd_session cookie keep host_cookie = false
-- (including those created by replicas that have not been upgraded yet, whose
-- INSERT does not name the column); only those may be presented under the legacy
-- ucd_session cookie name. The controller sets it to true for every session it
-- issues under the __Host- name.
ALTER TABLE public.sessions
    ADD COLUMN host_cookie boolean NOT NULL DEFAULT false;
