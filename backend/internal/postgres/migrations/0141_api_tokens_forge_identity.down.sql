-- Reapplying 0141 cannot recover these bindings. Require a fresh opt-in login.
ALTER TABLE public.api_tokens
    DROP CONSTRAINT api_tokens_forge_identity_check,
    DROP COLUMN forge_host,
    DROP COLUMN forge_user_id;
