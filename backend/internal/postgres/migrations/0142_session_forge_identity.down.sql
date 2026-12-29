-- Reapplying 0142 cannot recover sign-in observations.
ALTER TABLE public.sessions
    DROP CONSTRAINT sessions_forge_identity_check,
    DROP COLUMN forge_subject,
    DROP COLUMN forge_host,
    DROP COLUMN forge_user_id;
