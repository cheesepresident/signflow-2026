package email

import (
	"context"
	"log/slog"
	"strings"
	"time"
)

type Message struct {
	To      string
	Subject string
	HTML    string
	Text    string
}

type ReminderMessage struct {
	To        string
	Filename  string
	SignURL   string
	ExpiresAt *time.Time
}

type Sender interface {
	Send(ctx context.Context, msg Message) error
	SendReminder(ctx context.Context, msg ReminderMessage) error
}

func New(kind, apiKey, from string, log *slog.Logger) Sender {
	if strings.EqualFold(kind, "resend") {
		log.Info("email: using Resend sender", "from", from)
		return NewResendSender(apiKey, from)
	}
	log.Info("email: using console sender (links print to stdout, no email is sent)")
	return NewConsoleSender(nil)
}
