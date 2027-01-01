-- What copying this wallet alone would have made (model.CopyOnly). One row per wallet and
-- run has it: 30 days at ROTATION_DELAY_S. Older rows stay NULL.
ALTER TABLE scores ADD COLUMN copy_only JSONB;
