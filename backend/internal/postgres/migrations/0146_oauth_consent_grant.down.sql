-- Codes lose their entry. After a new upgrade their clients connect again.
ALTER TABLE public.oauth_authorization_codes
    DROP CONSTRAINT oauth_authorization_codes_grant_check,
    DROP COLUMN grant_revision,
    DROP COLUMN grant_id;
