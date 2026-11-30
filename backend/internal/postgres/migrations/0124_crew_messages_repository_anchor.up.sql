-- 0124: crew_messages.repository, the FOURTH crew-message anchor (#5713,
-- E116.4, ADR-151 D7). A repository anchor addresses everyone on a forge
-- repository (e.g. "kuhlman-labs/fishhawk"); like issue_ref and
-- decision_record_id it is run-less, so its crew_message_sent entry chains on
-- the account's global partition (ADR-081 D2 option 2) and run_id stays NULL.
--
-- Exactly one of the four anchor columns is set on a row: run_id, issue_ref,
-- decision_record_id or repository. The crew-message-v1 schema's anchor oneOf
-- enforces that upstream; the unset text columns hold '' (never NULL), which
-- is what lets crewmessage.Store.ListByAnchor match EXACTLY on all four.
--
-- NOT NULL DEFAULT '' backfills every pre-existing row as "no repository
-- anchor", which is what each of them is. The column is additive: pre-0124
-- store code never names it, so a binary that predates it reads and writes
-- this table unchanged. The table stays DERIVED from the audit chain; no
-- index is added, in parity with issue_ref.

ALTER TABLE crew_messages ADD COLUMN repository TEXT NOT NULL DEFAULT '';
