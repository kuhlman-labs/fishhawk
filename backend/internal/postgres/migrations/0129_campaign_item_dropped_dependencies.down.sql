-- Revert 0129: drop the campaign edge-drop record. A dropped edge stays absent
-- from depends_on; without the record the refresh re-adds any dropped edge the
-- tracker still reports (the pre-0129 monotone behaviour).
DROP TABLE IF EXISTS campaign_item_dropped_dependencies;
