-- Keep 0055's login slot, including on revocation. Only a displaced,
-- bound holder gives up its slot, retaining the former login and identity.
ALTER TABLE public.account_members
    ALTER COLUMN member_ref DROP NOT NULL,
    ADD COLUMN forge_host TEXT,
    ADD COLUMN forge_user_id BIGINT,
    ADD COLUMN revoked_at TIMESTAMPTZ,
    ADD COLUMN retired_member_ref TEXT,
    ADD COLUMN grant_revision BIGINT NOT NULL DEFAULT 1,
    ADD CONSTRAINT account_members_forge_identity_check CHECK (
        (forge_host IS NULL AND forge_user_id IS NULL)
        OR (
            forge_host IS NOT NULL
            AND forge_user_id IS NOT NULL
            -- Same locale-independent TrimSpace set as 0141 and 0142.
            AND btrim(forge_host, E' \t\n\u000B\f\r\u0085\u00A0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200A\u2028\u2029\u202F\u205F\u3000') <> ''
            AND forge_user_id > 0
        )
    ),
    ADD CONSTRAINT account_members_grant_state_check CHECK (
        grant_revision > 0 AND (
            (member_ref IS NOT NULL AND retired_member_ref IS NULL)
            OR (member_ref IS NULL AND retired_member_ref IS NOT NULL
                AND revoked_at IS NOT NULL AND forge_user_id IS NOT NULL)
        )
    ),
    ADD CONSTRAINT account_members_forge_identity_key
        UNIQUE (account_id, provider, forge_host, forge_user_id);

-- An observation cannot identify the admitting grant. Leave old cookies
-- unlinked and retain the admission ID even if the grant later disappears.
ALTER TABLE public.sessions ADD COLUMN admitted_grant_id UUID;
