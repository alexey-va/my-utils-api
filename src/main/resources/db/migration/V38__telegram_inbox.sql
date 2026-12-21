CREATE TABLE telegram_inbox (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    update_id BIGINT NOT NULL UNIQUE,
    chat_id BIGINT NOT NULL,
    payload JSON,
    state TEXT NOT NULL DEFAULT 'pending',
    finished_at TIMESTAMPTZ,
    CHECK (
        (state IN ('pending', 'running') AND payload IS NOT NULL AND finished_at IS NULL)
        OR (state IN ('done', 'uncertain') AND payload IS NULL AND finished_at IS NOT NULL)
    )
);

CREATE INDEX telegram_inbox_active_chat_idx ON telegram_inbox (chat_id, id) WHERE finished_at IS NULL;
CREATE INDEX telegram_inbox_finished_at_idx ON telegram_inbox (finished_at) WHERE finished_at IS NOT NULL;
