-- Disposable copies only. The migration driver runs this file as one
-- transaction. Exclude writers before inspection and through both ALTERs.
SET LOCAL row_security = off;
LOCK TABLE public.account_members, public.sessions IN ACCESS EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (SELECT FROM public.account_members WHERE retired_member_ref IS NOT NULL) THEN
        RAISE EXCEPTION '0144 down: retired account members exist';
    END IF;
    IF EXISTS (SELECT FROM public.account_members WHERE revoked_at IS NOT NULL) THEN
        RAISE EXCEPTION '0144 down: revoked account members exist';
    END IF;
    IF EXISTS (SELECT FROM public.account_members WHERE forge_user_id IS NOT NULL) THEN
        RAISE EXCEPTION '0144 down: bound account members exist';
    END IF;
    IF EXISTS (SELECT FROM public.sessions WHERE admitted_grant_id IS NOT NULL) THEN
        RAISE EXCEPTION '0144 down: session admission links exist';
    END IF;
END
$$;

ALTER TABLE public.account_members
    ALTER COLUMN member_ref SET NOT NULL,
    DROP CONSTRAINT account_members_forge_identity_key,
    DROP CONSTRAINT account_members_grant_state_check,
    DROP CONSTRAINT account_members_forge_identity_check,
    DROP COLUMN grant_revision,
    DROP COLUMN retired_member_ref,
    DROP COLUMN revoked_at,
    DROP COLUMN forge_user_id,
    DROP COLUMN forge_host;

ALTER TABLE public.sessions DROP COLUMN admitted_grant_id;
