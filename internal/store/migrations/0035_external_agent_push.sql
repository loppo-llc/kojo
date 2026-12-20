-- Outbound push notification configuration for external agents.
-- Holds non-secret JSON config (kind, endpoint URL, trigger rules, debounce
-- and rate-limit settings). Any secret (webhook bearer token, Muse Link
-- credentials) is stored in the encrypted CredentialStore under provider
-- "external_push", keyed by the external agent id.
ALTER TABLE external_agents ADD COLUMN push_config_json TEXT NOT NULL DEFAULT '';
