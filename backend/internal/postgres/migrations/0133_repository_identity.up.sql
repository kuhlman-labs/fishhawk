-- ADR-105 D1/D2, D7.1. The owner UUID records the last observation and
-- survives account deletion. Neither identity nor history confers access.
CREATE TABLE repositories (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    provider TEXT NOT NULL CHECK (provider IN ('github', 'gitlab')),
    forge_host TEXT NOT NULL CHECK (forge_host ~ '^[^[:space:]/@?#]+$' AND forge_host = lower(forge_host)),
    forge_repo_id TEXT NOT NULL CHECK (forge_repo_id ~ '^[1-9][0-9]*$'),
    account_id UUID,
    display_name TEXT NOT NULL CHECK (display_name ~ '[^[:space:]]'),
    CONSTRAINT repositories_identity_key UNIQUE (provider, forge_host, forge_repo_id),
    UNIQUE (id, provider, forge_host)
);

-- Observation times (including zero-width aliases) establish no prior
-- validity window. Historical interpretation belongs to #5330.
CREATE TABLE repository_names (
    provider TEXT NOT NULL,
    forge_host TEXT NOT NULL,
    name_folded TEXT NOT NULL,
    display_name TEXT NOT NULL,
    repository_id UUID NOT NULL,
    first_seen TIMESTAMPTZ NOT NULL,
    verified_at TIMESTAMPTZ NOT NULL,
    superseded_at TIMESTAMPTZ,
    CONSTRAINT repository_names_name_folded_check CHECK (name_folded ~ '[^[:space:]]' AND name_folded = lower(display_name)),
    CONSTRAINT repository_names_route_fkey FOREIGN KEY (repository_id, provider, forge_host)
        REFERENCES repositories (id, provider, forge_host)
);

CREATE UNIQUE INDEX repository_names_live_claim ON repository_names (provider, forge_host, name_folded)
    WHERE superseded_at IS NULL;
CREATE UNIQUE INDEX repository_names_live_repository ON repository_names (repository_id)
    WHERE superseded_at IS NULL;

-- ADR-057 tenant isolation and ADR-105. Offline only, no reader grants or
-- allow policies. #5329 must address scoped reads and policies before use.
ALTER TABLE repositories ENABLE ROW LEVEL SECURITY;
ALTER TABLE repositories FORCE ROW LEVEL SECURITY;
ALTER TABLE repository_names ENABLE ROW LEVEL SECURITY;
ALTER TABLE repository_names FORCE ROW LEVEL SECURITY;

ALTER TABLE runs ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE campaigns ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE refinement_drafts ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE refinement_filing_sessions ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE repo_acl_entries ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE decision_index ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE captain_read_watermarks ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE crew_messages ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE user_report_cursors ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE alert_incidents ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE merge_candidate_queue_entries ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE specialist_jobs ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE merge_queue_trains ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE merge_queue_verdicts ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE watch_seats ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE merge_base_occupancies ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE merge_windows ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE captain_requests ADD COLUMN repository_id UUID REFERENCES repositories (id);
ALTER TABLE merge_queue_external_advances ADD COLUMN repository_id UUID REFERENCES repositories (id);

-- Sort after the existing BEFORE UPDATE setters. A first binding alone
-- must not turn historical rows into recent operational activity.
CREATE FUNCTION fishhawk_keep_repo_bind_time() RETURNS trigger AS $$
BEGIN
    IF OLD.repository_id IS NULL AND NEW.repository_id IS NOT NULL
       AND to_jsonb(NEW) - 'repository_id' - 'updated_at' = to_jsonb(OLD) - 'repository_id' - 'updated_at' THEN
        NEW.updated_at := OLD.updated_at;
    END IF;
    RETURN NEW;
END;
$$ LANGUAGE plpgsql;

CREATE TRIGGER zz_repo_bind_time BEFORE UPDATE OF repository_id ON runs
    FOR EACH ROW EXECUTE FUNCTION fishhawk_keep_repo_bind_time();
CREATE TRIGGER zz_repo_bind_time BEFORE UPDATE OF repository_id ON campaigns
    FOR EACH ROW EXECUTE FUNCTION fishhawk_keep_repo_bind_time();
CREATE TRIGGER zz_repo_bind_time BEFORE UPDATE OF repository_id ON repo_acl_entries
    FOR EACH ROW EXECUTE FUNCTION fishhawk_keep_repo_bind_time();
CREATE TRIGGER zz_repo_bind_time BEFORE UPDATE OF repository_id ON merge_candidate_queue_entries
    FOR EACH ROW EXECUTE FUNCTION fishhawk_keep_repo_bind_time();
CREATE TRIGGER zz_repo_bind_time BEFORE UPDATE OF repository_id ON merge_queue_trains
    FOR EACH ROW EXECUTE FUNCTION fishhawk_keep_repo_bind_time();
