-- Revert 0124: drop crew_messages.repository.
--
-- Do NOT run this down to roll back E116.4 (#5713). A rollback reverts the
-- code but KEEPS this migration file and its column: the NOT NULL DEFAULT ''
-- column is harmless to the pre-0124 store code, which never names it. Never
-- run this down after deploying an older binary. This down exists for the
-- migration round-trip test and for resetting a development database.
--
-- If it is run, the table is derived from the audit chain, so a crew-message
-- rebuild reconstructs the rows; the repository-anchored chain entries
-- themselves stay on the chain.

ALTER TABLE crew_messages DROP COLUMN repository;
