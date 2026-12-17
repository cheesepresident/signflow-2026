-- +goose Up
-- +goose StatementBegin
ALTER TABLE documents
DROP CONSTRAINT documents_status_check;

ALTER TABLE documents
    ADD CONSTRAINT documents_status_check
        CHECK (status IN ('draft', 'sent', 'completed', 'expired'));

ALTER TABLE documents
    ADD COLUMN expires_at       TIMESTAMPTZ,
    ADD COLUMN last_reminded_at TIMESTAMPTZ,
    ADD COLUMN reminder_count   INT NOT NULL DEFAULT 0;

CREATE INDEX idx_documents_active_expiry
    ON documents (expires_at, last_reminded_at)
    WHERE status = 'sent';
-- +goose StatementEnd