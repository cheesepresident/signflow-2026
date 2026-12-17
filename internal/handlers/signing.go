package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"signflow-2026/internal/auth"
	"signflow-2026/internal/db"
	"signflow-2026/internal/email"
	"signflow-2026/internal/web"
)

const signerLinkTTL = 30 * 24 * time.Hour
const maxSignedNameLen = 200

func (h *Handlers) InviteSigners(w http.ResponseWriter, r *http.Request) {
	user := mustUser(r)
	id, ok := parseUUID(chiURLParam(r, "id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	doc, err := h.Queries.GetDocumentForOwner(r.Context(), db.GetDocumentForOwnerParams{ID: id, OwnerID: user.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.serverError(w, r, "get document", err)
		return
	}
	if doc.Status != "draft" {
		http.Error(w, "signers can only be invited while the document is a draft", http.StatusUnprocessableEntity)
		return
	}

	emails := parseEmails(r.FormValue("emails"))
	if len(emails) == 0 {
		h.renderDocumentDetail(w, r, doc, "Enter at least one valid email address.")
		return
	}

	now := time.Now()
	signerExpiresAt := pgtype.Timestamptz{Time: now.Add(signerLinkTTL), Valid: true}
	if doc.ExpiresAt.Valid {
		signerExpiresAt = doc.ExpiresAt
	}

	type invite struct{ email, link string }
	var invites []invite

	tx, err := h.Pool.Begin(r.Context())
	if err != nil {
		h.serverError(w, r, "begin tx", err)
		return
	}
	defer tx.Rollback(context.Background())
	q := h.Queries.WithTx(tx)

	for _, addr := range emails {
		raw, hash, err := auth.GenerateToken()
		if err != nil {
			h.serverError(w, r, "generate token", err)
			return
		}
		if _, err := q.CreateSigner(r.Context(), db.CreateSignerParams{
			DocumentID: doc.ID,
			Email:      addr,
			TokenHash:  hash,
			ExpiresAt:  signerExpiresAt,
		}); err != nil {
			h.serverError(w, r, "create signer", err)
			return
		}
		invites = append(invites, invite{email: addr, link: h.Cfg.BaseURL + "/sign/" + raw})
	}

	if _, err := q.MarkDocumentSent(r.Context(), db.MarkDocumentSentParams{ID: doc.ID, OwnerID: user.ID}); err != nil {
		h.serverError(w, r, "mark sent", err)
		return
	}
	if err := h.audit(r.Context(), q, doc.ID, evtSent,
		fmt.Sprintf("Sent for signature to %d signer(s): %s", len(emails), strings.Join(emails, ", ")),
		actorUser(user)); err != nil {
		h.serverError(w, r, "audit sent", err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		h.serverError(w, r, "commit", err)
		return
	}

	for _, inv := range invites {
		text := fmt.Sprintf(
			"You've been invited to sign \"%s\" on SignFlow.\n\n"+
				"Open your signing link:\n%s\n",
			doc.Filename, inv.link)
		if err := h.Mailer.Send(r.Context(), email.Message{
			To:      inv.email,
			Subject: fmt.Sprintf("Please sign \"%s\"", doc.Filename),
			Text:    text,
			HTML:    fmt.Sprintf(`<p>You've been invited to sign <strong>%s</strong>.</p><p><a href="%s">Open your signing link</a>.</p>`, doc.Filename, inv.link),
		}); err != nil {
			h.Log.Error("send signer invite", "err", err, "to", inv.email)
		}
	}
	h.Log.Info("document sent for signature", "id", doc.ID.String(), "signers", len(invites))

	http.Redirect(w, r, "/documents/"+doc.ID.String(), http.StatusSeeOther)
}

func (h *Handlers) SignPage(w http.ResponseWriter, r *http.Request) {
	signer, doc, ok := h.resolveSigner(w, r)
	if !ok {
		return
	}
	if signer.Status == "pending" && !isExpiredForSigning(doc, signer, time.Now()) {
		h.auditBestEffort(r.Context(), doc.ID, evtViewed,
			fmt.Sprintf("%s opened the signing link", signer.Email), actorSigner(signer))
	}
	h.renderSignState(w, r, signer, doc, "")
}

// SignDownload streams the document to a signer via their token (no account).
func (h *Handlers) SignDownload(w http.ResponseWriter, r *http.Request) {
	signer, doc, ok := h.resolveSigner(w, r)
	if !ok {
		return
	}
	if signer.Status == "pending" && isExpiredForSigning(doc, signer, time.Now()) {
		h.auditBestEffort(r.Context(), doc.ID, evtBadToken,
			fmt.Sprintf("Rejected download attempt via an expired link (%s)", signer.Email),
			actorSigner(signer))
		render(w, r, http.StatusGone, web.SignExpired(h.nav(r), expiredAtLabel(doc, signer)))
		return
	}
	h.streamDocument(w, r, doc)
}

// Sign records the signature: typed name + now + SHA-256 of the document at this
// moment. If this is the last outstanding signer, the document flips to completed.
func (h *Handlers) Sign(w http.ResponseWriter, r *http.Request) {
	signer, doc, ok := h.resolveSigner(w, r)
	if !ok {
		return
	}
	if signer.Status == "signed" {
		h.auditBestEffort(r.Context(), doc.ID, evtBadToken,
			fmt.Sprintf("Rejected repeat-sign attempt on an already-signed link (%s)", signer.Email),
			actorSigner(signer))
		h.renderSignState(w, r, signer, doc, "")
		return
	}

	if isExpiredForSigning(doc, signer, time.Now()) {
		h.auditBestEffort(r.Context(), doc.ID, evtBadToken,
			fmt.Sprintf("Rejected sign attempt via an expired link (%s)", signer.Email),
			actorSigner(signer))
		render(w, r, http.StatusGone, web.SignExpired(h.nav(r), expiredAtLabel(doc, signer)))
		return
	}

	name := strings.TrimSpace(r.FormValue("signed_name"))
	if name == "" || len(name) > maxSignedNameLen {
		h.renderSignState(w, r, signer, doc, "Please type your full name (up to 200 characters).")
		return
	}

	// The document hash AT SIGNING TIME — recomputed from the stored bytes right
	// now, not trusted from the record. This is what the signature attests to.
	integ, err := h.checkIntegrity(r.Context(), doc)
	if err != nil {
		h.serverError(w, r, "hash document", err)
		return
	}

	tx, err := h.Pool.Begin(r.Context())
	if err != nil {
		h.serverError(w, r, "begin tx", err)
		return
	}
	defer tx.Rollback(context.Background())
	q := h.Queries.WithTx(tx)

	n, err := q.SignSigner(r.Context(), db.SignSignerParams{
		ID:            signer.ID,
		SignedName:    &name,
		SignedDocHash: &integ.CurrentHash,
	})
	if err != nil {
		h.serverError(w, r, "sign", err)
		return
	}
	if n == 0 {
		_ = tx.Rollback(r.Context())
		h.SignPage(w, r)
		return
	}
	if err := h.audit(r.Context(), q, doc.ID, evtSigned,
		fmt.Sprintf("%s signed as %q (SHA-256 at signing %s)", signer.Email, name, shortHash(integ.CurrentHash)),
		actorSigner(signer)); err != nil {
		h.serverError(w, r, "audit signed", err)
		return
	}

	pending, err := q.CountPendingSigners(r.Context(), doc.ID)
	if err != nil {
		h.serverError(w, r, "count pending", err)
		return
	}
	if pending == 0 {
		if err := q.MarkDocumentCompleted(r.Context(), doc.ID); err != nil {
			h.serverError(w, r, "mark completed", err)
			return
		}
	}
	if err := tx.Commit(r.Context()); err != nil {
		h.serverError(w, r, "commit", err)
		return
	}
	h.Log.Info("document signed", "doc", doc.ID.String(), "signer", signer.Email, "hash", integ.CurrentHash, "remaining", pending)

	// PRG: redirect to GET so a refresh doesn't re-post.
	http.Redirect(w, r, r.URL.Path, http.StatusSeeOther)
}

// --- helpers ---

// resolveSigner loads the signer for the {token} param and its document. Writes
// the appropriate error page and returns ok=false when the token is unknown.
func (h *Handlers) resolveSigner(w http.ResponseWriter, r *http.Request) (db.Signer, db.Document, bool) {
	token := chiURLParam(r, "token")
	signer, err := h.Queries.GetSignerByToken(r.Context(), auth.HashToken(token))
	if errors.Is(err, pgx.ErrNoRows) {
		render(w, r, http.StatusNotFound, web.SignInvalid(h.nav(r)))
		return db.Signer{}, db.Document{}, false
	}
	if err != nil {
		h.serverError(w, r, "get signer", err)
		return db.Signer{}, db.Document{}, false
	}
	doc, err := h.Queries.GetDocument(r.Context(), signer.DocumentID)
	if err != nil {
		h.serverError(w, r, "get document", err)
		return db.Signer{}, db.Document{}, false
	}
	return signer, doc, true
}

// renderSignState shows the right signing page for the signer's state: expired,
// already-signed, or the sign form (with an optional error message).
func (h *Handlers) renderSignState(w http.ResponseWriter, r *http.Request, signer db.Signer, doc db.Document, errMsg string) {
	integ, err := h.checkIntegrity(r.Context(), doc)
	if err != nil {
		h.serverError(w, r, "hash document", err)
		return
	}
	if !integ.Matches {
		h.auditBestEffort(r.Context(), doc.ID, evtTamper,
			"Integrity check FAILED on signing view — stored file no longer matches the upload hash",
			actorSigner(signer))
	}

	nav := h.nav(r)
	docView := viewDocument(doc)
	integView := viewIntegrity(integ, doc)

	if signer.Status == "signed" {
		render(w, r, http.StatusOK, web.SignDone(nav, docView, integView, viewSigner(signer)))
		return
	}
	if isExpiredForSigning(doc, signer, time.Now()) {
		render(w, r, http.StatusGone, web.SignExpired(nav, expiredAtLabel(doc, signer)))
		return
	}
	token := chiURLParam(r, "token")
	render(w, r, http.StatusOK, web.SignForm(nav, docView, integView, signer.Email, token, errMsg))
}

// integrity is the result of recomputing the stored file's hash and comparing it
// to the hash recorded at upload.
type integrity struct {
	Matches     bool
	CurrentHash string
}

// checkIntegrity re-hashes the stored bytes and compares to doc.FileHash. A
// mismatch means the file changed after upload — the tamper-evidence property.
func (h *Handlers) checkIntegrity(ctx context.Context, doc db.Document) (integrity, error) {
	rc, err := h.Store.Open(ctx, doc.StorageKey)
	if err != nil {
		return integrity{}, err
	}
	defer rc.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, rc); err != nil {
		return integrity{}, err
	}
	cur := hex.EncodeToString(sum.Sum(nil))
	return integrity{Matches: cur == doc.FileHash, CurrentHash: cur}, nil
}

func isExpiredForSigning(doc db.Document, signer db.Signer, now time.Time) bool {
	if doc.Status == "expired" {
		return true
	}
	if doc.ExpiresAt.Valid && !now.Before(doc.ExpiresAt.Time) {
		return true
	}
	if signer.ExpiresAt.Valid && !now.Before(signer.ExpiresAt.Time) {
		return true
	}
	return false
}

func expiredAtLabel(doc db.Document, signer db.Signer) string {
	switch {
	case doc.ExpiresAt.Valid && signer.ExpiresAt.Valid:
		if doc.ExpiresAt.Time.Before(signer.ExpiresAt.Time) {
			return doc.ExpiresAt.Time.UTC().Format("2006-01-02 15:04 UTC")
		}
		return signer.ExpiresAt.Time.UTC().Format("2006-01-02 15:04 UTC")
	case doc.ExpiresAt.Valid:
		return doc.ExpiresAt.Time.UTC().Format("2006-01-02 15:04 UTC")
	case signer.ExpiresAt.Valid:
		return signer.ExpiresAt.Time.UTC().Format("2006-01-02 15:04 UTC")
	default:
		return ""
	}
}

func parseEmails(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ',' || r == ';' || r == ' ' || r == '\t'
	})
	seen := map[string]bool{}
	var out []string
	for _, f := range fields {
		addr := normalizeEmail(f)
		if addr == "" || seen[addr] || !validEmail(addr) {
			continue
		}
		seen[addr] = true
		out = append(out, addr)
	}
	return out
}
func (h *Handlers) ResendInvite(w http.ResponseWriter, r *http.Request) {
	user := mustUser(r)
	docID, ok := parseUUID(chiURLParam(r, "id"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	signerID, ok := parseUUID(chiURLParam(r, "signerID"))
	if !ok {
		http.NotFound(w, r)
		return
	}

	doc, err := h.Queries.GetDocumentForOwner(r.Context(), db.GetDocumentForOwnerParams{
		ID:      docID,
		OwnerID: user.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.serverError(w, r, "get document", err)
		return
	}

	signer, err := h.Queries.GetSignerForOwner(r.Context(), db.GetSignerForOwnerParams{
		ID:      signerID,
		ID_2:    doc.ID,
		OwnerID: user.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		h.serverError(w, r, "get signer", err)
		return
	}

	if signer.Status != "pending" {
		h.renderDocumentDetail(w, r, doc, "Only pending signers can have their invite resent.")
		return
	}

	// Because token_hash is stored hashed in DB, either rotate the token here
	// (if your schema allows updating token_hash) or send a reminder pointing to /sign/.
	raw, hash, err := auth.GenerateToken()
	if err != nil {
		h.serverError(w, r, "generate token", err)
		return
	}
	expiresAt := pgtype.Timestamptz{Time: time.Now().Add(signerLinkTTL), Valid: true}
	if doc.ExpiresAt.Valid {
		expiresAt = doc.ExpiresAt
	}
	if err := h.Queries.RotateSignerTokenHash(r.Context(), db.RotateSignerTokenHashParams{
		ID:        signer.ID,
		TokenHash: hash,
		ExpiresAt: expiresAt,
	}); err != nil {
		h.serverError(w, r, "rotate signer token", err)
		return
	}

	link := h.Cfg.BaseURL + "/sign/" + raw
	text := fmt.Sprintf(
		"Reminder: you've been invited to sign \"%s\" on SignFlow.\n\nOpen your signing link:\n%s\n",
		doc.Filename, link,
	)
	if err := h.Mailer.Send(r.Context(), email.Message{
		To:      signer.Email,
		Subject: fmt.Sprintf("Reminder: please sign \"%s\"", doc.Filename),
		Text:    text,
		HTML:    fmt.Sprintf(`<p>Reminder: you've been invited to sign <strong>%s</strong>.</p><p><a href="%s">Open your signing link</a>.</p>`, doc.Filename, link),
	}); err != nil {
		h.serverError(w, r, "send reminder email", err)
		return
	}

	h.auditBestEffort(r.Context(), doc.ID, evtSent,
		fmt.Sprintf("Resent signing invitation to %s", signer.Email),
		actorUser(user))

	http.Redirect(w, r, "/documents/"+doc.ID.String(), http.StatusSeeOther)
}
