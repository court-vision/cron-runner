package notify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

const resendURL = "https://api.resend.com/emails"

// Mailer sends emails through Resend. It is one request, made here rather than with
// Resend's own library, because that gives a refusal as a sentence and drops the name
// that tells an email that already went from one that didn't.
type Mailer struct {
	key    string
	from   string
	client *http.Client
}

// NewMailer makes a Mailer. transport is nil but in tests.
func NewMailer(key, from string, transport http.RoundTripper) *Mailer {
	return &Mailer{key: key, from: from, client: newClient(transport)}
}

// Send sends one email, once: Resend keeps the idempotency key for 24 hours, and
// answers a repeat with the first one's answer. An error never holds the address.
func (m *Mailer) Send(ctx context.Context, once, to, subject, body string) error {
	message, err := json.Marshal(map[string]any{
		"from":    "Court Vision <" + m.from + ">",
		"to":      []string{to},
		"subject": subject,
		"text":    body,
	})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, resendURL, bytes.NewReader(message))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+m.key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", once)
	res, err := m.client.Do(req)
	if err != nil {
		return cause(err)
	}
	defer res.Body.Close()
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return nil
	}
	// Its message may quote the address, so only its name is told on
	var refused struct {
		Name string `json:"name"`
	}
	said, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	_ = json.Unmarshal(said, &refused)
	if refused.Name == "invalid_idempotent_request" {
		return nil // an email has gone under this key, with another text
	}
	return fmt.Errorf("Resend answered %d %s", res.StatusCode, cut(refused.Name, 60))
}

// idempotencyKey names one notification to one user for Resend, which takes 256
// characters and no odd ones.
func idempotencyKey(user UserID, key string) string {
	sum := sha256.Sum256([]byte(strconv.Itoa(int(user)) + "\n" + key))
	return "notifier-" + hex.EncodeToString(sum[:])
}
