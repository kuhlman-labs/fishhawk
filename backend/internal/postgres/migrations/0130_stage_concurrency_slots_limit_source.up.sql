-- 0130: stage_concurrency_slots limit provenance (ADR-154 D3, #5745). Each
-- slot row records WHERE its slot_limit came from, beside the limit itself.
-- backend/internal/concurrency is the only writer; its README § "Limit
-- provenance (ADR-154 D3)" is the contract.
--
-- limit_source is the rung that governed the group's limit for this stage:
-- spec (the stage's declared value), declaration (a fresh host-dispatcher
-- declaration), fishhawkd_default (a fishhawkd --default-host-* flag) or
-- default (a built-in or stage-type default). Every Admit writes it on every
-- evaluation, so a queued row holds its latest evaluation; the held mark never
-- rewrites it, so a held row keeps its admission-time value for the episode.
-- NULL is a row written before this migration (or by a binary that predates
-- it): read surfaces render it `unavailable`, never `default`, and never
-- reconstruct it from the current heartbeat.
--
-- ignored_declaration names a host-dispatcher declaration that did NOT govern:
-- stale (a found exact-account heartbeat row past its freshness window that
-- carries a valid value for the group, recorded in ignored_declaration_limit)
-- or dropped (a fresh row whose declaration was cleared at ingest, ADR-094 A6
-- item 1; it carries no limit). Both NULL when nothing was ignored. The limit
-- CHECK compares with IS NOT DISTINCT FROM, not =: with a NULL reason, `=`
-- yields NULL and a CHECK accepts NULL, so a reasonless limit would pass. The
-- stale-limit CHECK is the converse: a stale reason must carry its limit, so
-- a raw write cannot leave a {stale} entry with no value to render.
--
-- Additive and nullable, so a reverted binary ignores the columns (ADR-154 D2
-- upgrade note). No index: every read already filters by stage_id.
ALTER TABLE stage_concurrency_slots
  ADD COLUMN limit_source TEXT NULL
    CONSTRAINT stage_concurrency_slots_limit_source_check
    CHECK (limit_source IS NULL OR limit_source IN ('spec', 'declaration', 'fishhawkd_default', 'default')),
  ADD COLUMN ignored_declaration TEXT NULL
    CONSTRAINT stage_concurrency_slots_ignored_declaration_check
    CHECK (ignored_declaration IS NULL OR ignored_declaration IN ('stale', 'dropped')),
  ADD COLUMN ignored_declaration_limit INT NULL
    CONSTRAINT stage_concurrency_slots_ignored_declaration_limit_check
    CHECK (ignored_declaration_limit IS NULL OR (ignored_declaration IS NOT DISTINCT FROM 'stale' AND ignored_declaration_limit BETWEEN 1 AND 64)),
  ADD CONSTRAINT stage_concurrency_slots_stale_limit_required_check
    CHECK (ignored_declaration IS DISTINCT FROM 'stale' OR ignored_declaration_limit IS NOT NULL);
