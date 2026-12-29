-- An old session has no observation. Explicit presence checks exclude
-- partial tuples even when a comparison would yield UNKNOWN.
ALTER TABLE public.sessions
    ADD COLUMN forge_subject TEXT,
    ADD COLUMN forge_host TEXT,
    ADD COLUMN forge_user_id BIGINT,
    ADD CONSTRAINT sessions_forge_identity_check CHECK (
        (forge_subject IS NULL AND forge_host IS NULL AND forge_user_id IS NULL)
        OR (
            forge_subject IS NOT NULL
            AND forge_host IS NOT NULL
            AND forge_user_id IS NOT NULL
            -- Match Go's TrimSpace whitespace set independently of locale.
            AND btrim(forge_subject, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
            AND btrim(forge_host, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
            AND forge_user_id > 0
        )
    );
