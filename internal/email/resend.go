package email

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"time"
)

type ResendSender struct {
	apiKey string
	from   string
	client *http.Client
}

func NewResendSender(apiKey, from string) *ResendSender {
	if from == "" {
		from = "SignFlow <onboarding@resend.dev>"
	}
	return &ResendSender{
		apiKey: apiKey,
		from:   from,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func (s *ResendSender) Send(ctx context.Context, msg Message) error {
	payload := map[string]any{
		"from":    s.from,
		"to":      []string{msg.To},
		"subject": msg.Subject,
		"html":    msg.HTML,
		"text":    msg.Text,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.resend.com/emails", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		return fmt.Errorf("resend: unexpected status %d", resp.StatusCode)
	}
	return nil
}

func (s *ResendSender) SendReminder(ctx context.Context, msg ReminderMessage) error {
	subject := fmt.Sprintf("Reminder: please sign %s", msg.Filename)

	expiryHTML := ""
	expiryText := ""
	if msg.ExpiresAt != nil {
		formatted := msg.ExpiresAt.UTC().Format(time.RFC1123)
		expiryHTML = fmt.Sprintf("<p>This signing link expires on <strong>%s</strong>.</p>", html.EscapeString(formatted))
		expiryText = fmt.Sprintf("\nThis signing link expires on %s.", formatted)
	}

	htmlBody := fmt.Sprintf(
		"<p>This is a reminder to review and sign <strong>%s</strong>.</p>%s<p><a href=\"%s\">Review &amp; Sign Document</a></p>",
		html.EscapeString(msg.Filename),
		expiryHTML,
		html.EscapeString(msg.SignURL),
	)
	textBody := fmt.Sprintf(
		"This is a reminder to review and sign %s.%s\nReview & Sign Document: %s",
		msg.Filename,
		expiryText,
		msg.SignURL,
	)

	return s.Send(ctx, Message{
		To:      msg.To,
		Subject: subject,
		HTML:    htmlBody,
		Text:    textBody,
	})
}
