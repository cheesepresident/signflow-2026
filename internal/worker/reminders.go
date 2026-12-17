package worker

import (
	"context"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"signflow-2026/internal/db"
	"signflow-2026/internal/email"
)

type ReminderConfig struct {
	Interval      time.Duration
	MaxReminders  int32
	CooldownHours int32
	BatchLimit    int32
	BaseURL       string
}

type TokenRotator interface {
	RotateSignerToken(ctx context.Context, signerID pgtype.UUID, expiresAt pgtype.Timestamptz) (rawToken string, err error)
}

type ReminderWorker struct {
	queries *db.Queries
	mailer  email.Sender
	rotator TokenRotator
	cfg     ReminderConfig
	log     *slog.Logger
}

func NewReminderWorker(
	queries *db.Queries,
	mailer email.Sender,
	rotator TokenRotator,
	cfg ReminderConfig,
	log *slog.Logger,
) *ReminderWorker {
	if cfg.Interval <= 0 {
		cfg.Interval = time.Hour
	}
	if cfg.MaxReminders <= 0 {
		cfg.MaxReminders = 3
	}
	if cfg.CooldownHours <= 0 {
		cfg.CooldownHours = 48
	}
	if cfg.BatchLimit <= 0 {
		cfg.BatchLimit = 50
	}
	if log == nil {
		log = slog.Default()
	}
	return &ReminderWorker{
		queries: queries,
		mailer:  mailer,
		rotator: rotator,
		cfg:     cfg,
		log:     log,
	}
}

func (w *ReminderWorker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.cfg.Interval)
	defer ticker.Stop()

	w.Tick(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			w.Tick(ctx)
		}
	}
}

func (w *ReminderWorker) Tick(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	expired, err := w.queries.ExpireOverdueDocuments(ctx)
	if err != nil {
		w.log.Error("reminders: expire overdue documents failed", "err", err)
	} else if expired > 0 {
		w.log.Info("reminders: expired overdue documents", "count", expired)
	}

	rows, err := w.queries.ListDocumentsNeedingReminder(ctx, db.ListDocumentsNeedingReminderParams{
		ReminderCount: w.cfg.MaxReminders,
		Column2:       w.cfg.CooldownHours,
		Limit:         w.cfg.BatchLimit,
	})
	if err != nil {
		w.log.Error("reminders: list documents needing reminder failed", "err", err)
		return
	}

	remindedDocs := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}

		rawToken, err := w.rotator.RotateSignerToken(ctx, row.SignerID, row.SignerExpiresAt)
		if err != nil {
			w.log.Error("reminders: rotate signer token failed",
				"doc_id", row.DocumentID,
				"signer_id", row.SignerID,
				"err", err,
			)
			continue
		}

		var expiresAt *time.Time
		if row.ExpiresAt.Valid {
			t := row.ExpiresAt.Time
			expiresAt = &t
		}

		signURL := w.cfg.BaseURL + "/sign/" + rawToken
		err = w.mailer.SendReminder(ctx, email.ReminderMessage{
			To:        row.SignerEmail,
			Filename:  row.Filename,
			SignURL:   signURL,
			ExpiresAt: expiresAt,
		})
		if err != nil {
			w.log.Error("reminders: send email failed",
				"doc_id", row.DocumentID,
				"signer_id", row.SignerID,
				"err", err,
			)
			continue
		}

		docKey := string(row.DocumentID.Bytes[:])
		if _, already := remindedDocs[docKey]; already {
			continue
		}
		if _, err := w.queries.MarkDocumentReminded(ctx, row.DocumentID); err != nil {
			w.log.Error("reminders: mark document reminded failed",
				"doc_id", row.DocumentID,
				"err", err,
			)
			continue
		}
		remindedDocs[docKey] = struct{}{}
	}
}
