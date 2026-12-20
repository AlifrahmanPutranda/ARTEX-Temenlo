-- Per-profile HTTP error rules (JSON array of {status, action, hard_failure}).
-- Empty = inherit the global rules from the llm_retry_policy setting.
ALTER TABLE llm_profiles
    ADD COLUMN IF NOT EXISTS retry_error_rules JSONB NOT NULL DEFAULT '[]'::jsonb;
