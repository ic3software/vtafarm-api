-- Bring the seeded resource defaults in line with the values applied by hand
-- to production and staging on 2026-12-02 (ic3software/devops#174), so that
-- every environment creates new workloads with the same memory profile.
--
-- Each UPDATE matches only a row that still holds the factory values seeded by
-- 000055. A row an administrator has already changed is left alone, which makes
-- this a no-op on the two clusters that were edited through the Farm UI.
-- Existing deployments are not touched: this table only shapes new workloads.
UPDATE resource_defaults
SET memory_request = '32Mi', updated_at = NOW()
WHERE component = 'vta' AND memory_request = '16Mi' AND memory_limit = '64Mi';

UPDATE resource_defaults
SET memory_request = '32Mi', updated_at = NOW()
WHERE component = 'dids' AND memory_request = '64Mi' AND memory_limit = '128Mi';

UPDATE resource_defaults
SET memory_request = '32Mi', memory_limit = '128Mi', updated_at = NOW()
WHERE component = 'trust-registry' AND memory_request = '64Mi' AND memory_limit = '256Mi';
