-- Disposable reversal only. ADR-105 D7.5 leaves bindings in place on binary rollback.
DROP TRIGGER zz_repo_bind_time ON runs;
DROP TRIGGER zz_repo_bind_time ON campaigns;
DROP TRIGGER zz_repo_bind_time ON repo_acl_entries;
DROP TRIGGER zz_repo_bind_time ON merge_candidate_queue_entries;
DROP TRIGGER zz_repo_bind_time ON merge_queue_trains;
DROP FUNCTION fishhawk_keep_repo_bind_time();

ALTER TABLE runs DROP COLUMN repository_id;
ALTER TABLE campaigns DROP COLUMN repository_id;
ALTER TABLE refinement_drafts DROP COLUMN repository_id;
ALTER TABLE refinement_filing_sessions DROP COLUMN repository_id;
ALTER TABLE repo_acl_entries DROP COLUMN repository_id;
ALTER TABLE decision_index DROP COLUMN repository_id;
ALTER TABLE captain_read_watermarks DROP COLUMN repository_id;
ALTER TABLE crew_messages DROP COLUMN repository_id;
ALTER TABLE user_report_cursors DROP COLUMN repository_id;
ALTER TABLE alert_incidents DROP COLUMN repository_id;
ALTER TABLE merge_candidate_queue_entries DROP COLUMN repository_id;
ALTER TABLE specialist_jobs DROP COLUMN repository_id;
ALTER TABLE merge_queue_trains DROP COLUMN repository_id;
ALTER TABLE merge_queue_verdicts DROP COLUMN repository_id;
ALTER TABLE watch_seats DROP COLUMN repository_id;
ALTER TABLE merge_base_occupancies DROP COLUMN repository_id;
ALTER TABLE merge_windows DROP COLUMN repository_id;
ALTER TABLE captain_requests DROP COLUMN repository_id;
ALTER TABLE merge_queue_external_advances DROP COLUMN repository_id;

DROP TABLE repository_names;
DROP TABLE repositories;
