-- Revert 0126: drop merge_base_occupancies. No other table references it,
-- so dropping it loses only occupancy rows a reverted binary ignores.
DROP TABLE IF EXISTS merge_base_occupancies;
