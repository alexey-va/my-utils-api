CREATE TABLE scheduled_jobs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    kind TEXT NOT NULL CHECK (kind IN ('notification', 'report_now', 'evening', 'weekly')),
    chat_id BIGINT NOT NULL,
    due_at TIMESTAMPTZ,
    zone_id TEXT NOT NULL,
    minute_of_day SMALLINT NOT NULL DEFAULT 0 CHECK (minute_of_day BETWEEN 0 AND 1439),
    message TEXT,
    reminder_state JSONB NOT NULL DEFAULT '{}',
    attempts SMALLINT NOT NULL DEFAULT 0,
    retry_at TIMESTAMPTZ,
    CHECK (kind IN ('evening', 'weekly') OR due_at IS NOT NULL),
    CHECK ((kind = 'notification') = (message IS NOT NULL))
);

-- A paused recurring job keeps the gaps already mentioned to this chat.
CREATE UNIQUE INDEX scheduled_jobs_recurring ON scheduled_jobs (kind, chat_id)
    WHERE kind IN ('evening', 'weekly');
CREATE INDEX scheduled_jobs_due ON scheduled_jobs (due_at, id) WHERE due_at IS NOT NULL;
