-- Reuse ai_jobs_expiry, which already covers the bounded active queue.
ALTER TABLE ai_jobs ADD COLUMN waiting_since TIMESTAMPTZ CHECK (isfinite(waiting_since));
ALTER TABLE ai_consents ADD COLUMN automatic BOOLEAN NOT NULL DEFAULT false;
