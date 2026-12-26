-- Operator-reported, display-only estimates. Authoritative budget inputs remain
-- the signed trace/reviewer ledger and the runs.cost_usd_total rollup.
CREATE TABLE operator_model_usage (
    attribution_scope text NOT NULL,
    turn_id text NOT NULL,
    run_id uuid NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    reported_by text NOT NULL,
    reported_at timestamptz NOT NULL DEFAULT now(),
    usage jsonb NOT NULL,
    estimated_usd double precision CHECK (estimated_usd >= 0),
    pricing_as_of text NOT NULL,
    PRIMARY KEY (attribution_scope, turn_id)
);
CREATE INDEX operator_model_usage_run_idx ON operator_model_usage (run_id);
