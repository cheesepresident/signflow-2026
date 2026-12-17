-- name: ExpireOverdueDocuments :execrows
UPDATE documents
SET status = 'expired'
WHERE status = 'sent'
  AND expires_at IS NOT NULL
  AND expires_at <= NOW();

-- name: ListDocumentsNeedingReminder :many
SELECT
    d.id AS document_id,
    d.filename,
    d.expires_at,
    d.reminder_count,
    s.id AS signer_id,
    s.email AS signer_email,
    s.expires_at AS signer_expires_at
FROM documents d
         JOIN signers s ON s.document_id = d.id
WHERE d.status = 'sent'
  AND (d.expires_at IS NULL OR d.expires_at > NOW())
  AND d.reminder_count < $1
  AND COALESCE(d.last_reminded_at, d.created_at) <= NOW() - ($2 * INTERVAL '1 hour')
  AND s.status = 'pending'
  AND s.signed_at IS NULL
ORDER BY d.created_at ASC, s.id ASC
    LIMIT $3;

-- name: MarkDocumentReminded :one
UPDATE documents
SET last_reminded_at = NOW(),
    reminder_count = reminder_count + 1
WHERE id = $1
    RETURNING id, last_reminded_at, reminder_count;

-- name: SetDocumentExpiration :one
UPDATE documents
SET expires_at = $2
WHERE id = $1
  AND owner_id = $3
    RETURNING id, status, expires_at;