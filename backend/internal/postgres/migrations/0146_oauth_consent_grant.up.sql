-- The workspace entry, in one exact revision, that approved the code. Earlier
-- codes stay NULL and give no further tokens. As with the sessions' admission
-- link, no foreign key: the ID outlives a deleted entry and matches nothing.
ALTER TABLE public.oauth_authorization_codes
    ADD COLUMN grant_id UUID,
    ADD COLUMN grant_revision BIGINT,
    ADD CONSTRAINT oauth_authorization_codes_grant_check CHECK (
        (grant_id IS NULL AND grant_revision IS NULL)
        OR (grant_id IS NOT NULL AND grant_revision IS NOT NULL AND grant_revision > 0)
    );
