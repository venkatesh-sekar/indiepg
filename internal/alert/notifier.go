package alert

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/venkatesh-sekar/indiepg/internal/core"
)

// Notifier delivers an Event to a notification channel. Implementations must be
// safe to call concurrently and must honor ctx cancellation. SendTest delivers
// a synthetic "this is a test" notification so the operator can confirm a
// channel is wired correctly from the panel's "send test" button.
type Notifier interface {
	Name() string
	Send(ctx context.Context, ev Event) error
	SendTest(ctx context.Context) error
}

// httpDo is the minimal HTTP surface the notifiers need. *http.Client satisfies
// it; tests inject a fake to assert request shape without real network IO.
type httpDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// defaultClient returns the provided client or a sane default with a timeout so
// a hung collector never blocks the eval/notify loop forever.
func defaultClient(client *http.Client) httpDoer {
	if client != nil {
		return client
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func eventTitle(ev Event) string {
	if ev.State == StateResolved {
		return fmt.Sprintf("[RESOLVED] %s", ev.Rule.Name)
	}
	return fmt.Sprintf("[%s] %s", strings.ToUpper(string(ev.Rule.Severity)), ev.Rule.Name)
}

// pushoverPriority maps a severity to a Pushover priority value.
//
//	info     -> -1 (low / no sound)
//	warning  ->  0 (normal)
//	critical ->  1 (high)
func pushoverPriority(sev Severity) int {
	switch sev {
	case SeverityInfo:
		return -1
	case SeverityCritical:
		return 1
	default:
		return 0
	}
}

const pushoverAPIURL = "https://api.pushover.net/1/messages.json"

// PushoverNotifier delivers events to Pushover (https://pushover.net) using an
// application token and a user/group key.
type PushoverNotifier struct {
	client httpDoer
	apiURL string
	token  string
	user   string
}

// NewPushover constructs a Pushover notifier. A nil client uses a default
// http.Client with a timeout.
func NewPushover(client *http.Client, token, user string) *PushoverNotifier {
	return &PushoverNotifier{
		client: defaultClient(client),
		apiURL: pushoverAPIURL,
		token:  token,
		user:   user,
	}
}

// Name identifies the channel.
func (n *PushoverNotifier) Name() string { return "pushover" }

// Send delivers an event to Pushover.
func (n *PushoverNotifier) Send(ctx context.Context, ev Event) error {
	return n.post(ctx, eventTitle(ev), ev.Message, pushoverPriority(ev.Rule.Severity))
}

// SendTest delivers a synthetic test notification.
func (n *PushoverNotifier) SendTest(ctx context.Context) error {
	return n.post(ctx, "indiepg test alert",
		"This is a test notification from indiepg. If you can read this, Pushover is configured correctly.", 0)
}

func (n *PushoverNotifier) post(ctx context.Context, title, message string, priority int) error {
	if n.token == "" || n.user == "" {
		return core.ValidationError("pushover notifier missing token or user")
	}
	form := url.Values{}
	form.Set("token", n.token)
	form.Set("user", n.user)
	form.Set("title", title)
	form.Set("message", message)
	form.Set("priority", strconv.Itoa(priority))

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.apiURL,
		strings.NewReader(form.Encode()))
	if err != nil {
		return core.InternalError("build pushover request").Wrap(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := n.client.Do(req)
	if err != nil {
		return core.ExecError("pushover request failed").Wrap(err)
	}
	defer drainClose(resp.Body)

	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return core.ExecError("pushover returned status %d", resp.StatusCode).
			WithDetail("body", strings.TrimSpace(string(body)))
	}
	return nil
}

// WebhookNotifier POSTs a JSON payload to an arbitrary URL (Slack, Discord,
// n8n, or a custom endpoint). The payload is a stable JSON document describing
// the event.
type WebhookNotifier struct {
	client httpDoer
	name   string
	url    string
}

// NewWebhook constructs a generic webhook notifier targeting url.
func NewWebhook(client *http.Client, url string) *WebhookNotifier {
	return &WebhookNotifier{
		client: defaultClient(client),
		name:   "webhook",
		url:    url,
	}
}

// NewSlack constructs a Slack incoming-webhook notifier.
func NewSlack(client *http.Client, url string) *WebhookNotifier {
	return &WebhookNotifier{
		client: defaultClient(client),
		name:   "slack",
		url:    url,
	}
}

// NewDiscord constructs a Discord incoming-webhook notifier.
func NewDiscord(client *http.Client, url string) *WebhookNotifier {
	return &WebhookNotifier{
		client: defaultClient(client),
		name:   "discord",
		url:    url,
	}
}

// Name identifies the channel.
func (n *WebhookNotifier) Name() string {
	if n.name != "" {
		return n.name
	}
	return "webhook"
}

// webhookPayload is the JSON body POSTed to the webhook URL.
//
// Text and Content carry the same human-readable summary so the payload is
// accepted by the incoming-webhook endpoints the panel advertises: Slack
// requires a top-level "text" (else HTTP 400 invalid_payload) and Discord
// requires a top-level "content" (else HTTP 400 "Cannot send an empty
// message"). Both services ignore the extra structured fields below when their
// required key is present, and a generic/n8n endpoint sees the full document —
// so one payload satisfies all three without host-sniffing.
type webhookPayload struct {
	Text      string    `json:"text"`           // Slack incoming-webhook required key
	Content   string    `json:"content"`        // Discord incoming-webhook required key
	Event     string    `json:"event"`          // "firing" | "resolved" | "test"
	Rule      string    `json:"rule,omitempty"` // rule id
	Name      string    `json:"name,omitempty"` // rule name
	Severity  string    `json:"severity,omitempty"`
	Metric    string    `json:"metric,omitempty"`
	Value     float64   `json:"value"`
	Threshold float64   `json:"threshold,omitempty"`
	Message   string    `json:"message"`
	Timestamp time.Time `json:"timestamp"`
}

// webhookSummary builds the one-line human-readable text used for the Slack
// "text" / Discord "content" keys.
func webhookSummary(ev Event) string {
	switch {
	case ev.State == StateResolved:
		return fmt.Sprintf("[RESOLVED] %s: %s", ev.Rule.Name, ev.Message)
	default:
		return fmt.Sprintf("[%s] %s: %s", strings.ToUpper(string(ev.Rule.Severity)), ev.Rule.Name, ev.Message)
	}
}

// Send delivers an event to the webhook.
func (n *WebhookNotifier) Send(ctx context.Context, ev Event) error {
	event := "firing"
	if ev.State == StateResolved {
		event = "resolved"
	}
	summary := webhookSummary(ev)
	payload := webhookPayload{
		Text:      summary,
		Content:   summary,
		Event:     event,
		Rule:      ev.Rule.ID,
		Name:      ev.Rule.Name,
		Severity:  string(ev.Rule.Severity),
		Metric:    ev.Rule.Metric,
		Value:     ev.Value,
		Threshold: ev.Rule.Threshold,
		Message:   ev.Message,
		Timestamp: ev.FiredAt.UTC(),
	}
	return n.post(ctx, payload)
}

// SendTest delivers a synthetic test payload.
func (n *WebhookNotifier) SendTest(ctx context.Context) error {
	const msg = "This is a test notification from indiepg."
	payload := webhookPayload{
		Text:      msg,
		Content:   msg,
		Event:     "test",
		Message:   msg,
		Timestamp: time.Now().UTC(),
	}
	return n.post(ctx, payload)
}

func (n *WebhookNotifier) post(ctx context.Context, payload webhookPayload) error {
	if n.url == "" {
		return core.ValidationError("%s notifier missing url", n.Name())
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return core.InternalError("marshal webhook payload").Wrap(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		// The webhook URL may embed an auth token (Slack/Discord/n8n put the secret
		// in the URL path/query). This error is logged by the dispatch loop AND
		// returned to the operator's "send test", so it must never carry the URL —
		// neither interpolated (%q) nor via the wrapped url.Parse error, whose text
		// re-embeds the raw URL. Fail loud with a redaction-safe, actionable message.
		return core.ValidationError("the configured %s URL is not a valid request target", n.Name()).
			WithHint("re-check the URL for this channel")
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := n.client.Do(req)
	if err != nil {
		// Do NOT wrap err: a transport failure from http.Client is a *url.Error
		// whose text embeds the full request URL (token and all). Surface a
		// redaction-safe message instead of leaking it to the logs / API response.
		return core.ExecError("%s request failed", n.Name()).
			WithHint("the endpoint could not be reached; verify the URL and that the endpoint is up")
	}
	defer drainClose(resp.Body)

	if resp.StatusCode/100 != 2 {
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return core.ExecError("%s returned status %d", n.Name(), resp.StatusCode).
			WithDetail("body", strings.TrimSpace(string(rb)))
	}
	return nil
}

const telegramAPIURL = "https://api.telegram.org/bot%s/sendMessage"

// TelegramNotifier sends messages through a Telegram bot into a chat id.
type TelegramNotifier struct {
	client httpDoer
	apiURL string
	token  string
	chatID string
}

// NewTelegram constructs a Telegram Bot API notifier.
func NewTelegram(client *http.Client, token, chatID string) *TelegramNotifier {
	return &TelegramNotifier{
		client: defaultClient(client),
		apiURL: telegramAPIURL,
		token:  token,
		chatID: chatID,
	}
}

func (n *TelegramNotifier) Name() string { return "telegram" }

func (n *TelegramNotifier) Send(ctx context.Context, ev Event) error {
	return n.post(ctx, eventTitle(ev)+"\n"+ev.Message)
}

func (n *TelegramNotifier) SendTest(ctx context.Context) error {
	return n.post(ctx, "indiepg test alert\nThis is a test notification from indiepg. If you can read this, Telegram is configured correctly.")
}

func (n *TelegramNotifier) post(ctx context.Context, message string) error {
	if n.token == "" || n.chatID == "" {
		return core.ValidationError("telegram notifier missing bot token or chat id")
	}
	form := url.Values{}
	form.Set("chat_id", n.chatID)
	form.Set("text", message)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf(n.apiURL, n.token),
		strings.NewReader(form.Encode()))
	if err != nil {
		return core.ValidationError("the configured telegram bot token is not a valid request target").
			WithHint("re-check the bot token for this channel")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := n.client.Do(req)
	if err != nil {
		return core.ExecError("telegram request failed").
			WithHint("Telegram could not be reached; verify the bot token and network connectivity")
	}
	defer drainClose(resp.Body)

	if resp.StatusCode/100 != 2 {
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return core.ExecError("telegram returned status %d", resp.StatusCode).
			WithDetail("body", strings.TrimSpace(string(rb)))
	}
	return nil
}

// EmailNotifier sends plain-text alert emails via an SMTP server. SMTP is part
// of the standard library, so email can be first-class without a new dependency.
type EmailNotifier struct {
	addr     string
	host     string
	username string
	password string
	from     string
	to       string
	timeout  time.Duration
}

// NewEmail constructs an SMTP email notifier.
func NewEmail(host string, port int, username, password, from, to string) *EmailNotifier {
	if port == 0 {
		port = 587
	}
	return &EmailNotifier{
		addr:     net.JoinHostPort(host, strconv.Itoa(port)),
		host:     host,
		username: username,
		password: password,
		from:     from,
		to:       to,
		timeout:  15 * time.Second,
	}
}

func (n *EmailNotifier) Name() string { return "email" }

func (n *EmailNotifier) Send(ctx context.Context, ev Event) error {
	return n.send(ctx, eventTitle(ev), ev.Message)
}

func (n *EmailNotifier) SendTest(ctx context.Context) error {
	return n.send(ctx, "indiepg test alert", "This is a test notification from indiepg. If you can read this, email alerts are configured correctly.")
}

func (n *EmailNotifier) send(ctx context.Context, subject, body string) error {
	if n.host == "" || n.from == "" || n.to == "" {
		return core.ValidationError("email notifier missing smtp host, from, or to")
	}
	if n.timeout <= 0 {
		n.timeout = 15 * time.Second
	}

	dialer := &net.Dialer{Timeout: n.timeout}
	conn, err := dialer.DialContext(ctx, "tcp", n.addr)
	if err != nil {
		return core.ExecError("email smtp connection failed").
			WithHint("the SMTP server could not be reached; verify the host, port, and firewall")
	}
	defer conn.Close()

	// The dialer only bounds the TCP connect. Bound the whole SMTP exchange too,
	// so a server that accepts but never replies cannot hang the alert job (and,
	// with it, every other channel and shutdown). Cancelling ctx also aborts any
	// blocked read/write by closing the conn.
	if err := conn.SetDeadline(time.Now().Add(n.timeout)); err != nil {
		return core.ExecError("email smtp connection failed").Wrap(err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	c, err := smtp.NewClient(conn, n.host)
	if err != nil {
		return core.ExecError("email smtp handshake failed").Wrap(err)
	}
	defer c.Close()

	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: n.host, MinVersion: tls.VersionTLS12}); err != nil {
			return core.ExecError("email starttls failed").Wrap(err)
		}
	}
	if n.username != "" || n.password != "" {
		if err := c.Auth(smtp.PlainAuth("", n.username, n.password, n.host)); err != nil {
			return core.ExecError("email smtp auth failed")
		}
	}
	if err := c.Mail(n.from); err != nil {
		return core.ExecError("email sender rejected").Wrap(err)
	}
	for _, rcpt := range strings.Split(n.to, ",") {
		rcpt = strings.TrimSpace(rcpt)
		if rcpt == "" {
			continue
		}
		if err := c.Rcpt(rcpt); err != nil {
			return core.ExecError("email recipient rejected").Wrap(err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return core.ExecError("email data command failed").Wrap(err)
	}
	msg := "From: " + n.from + "\r\n" +
		"To: " + n.to + "\r\n" +
		"Subject: " + sanitizeHeader(subject) + "\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		body + "\r\n"
	if _, err := io.WriteString(w, msg); err != nil {
		_ = w.Close()
		return core.ExecError("email write failed").Wrap(err)
	}
	if err := w.Close(); err != nil {
		return core.ExecError("email send failed").Wrap(err)
	}
	if err := c.Quit(); err != nil {
		return core.ExecError("email quit failed").Wrap(err)
	}
	return nil
}

func sanitizeHeader(s string) string {
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

// drainClose drains and closes a response body so the underlying connection can
// be reused, ignoring errors.
func drainClose(rc io.ReadCloser) {
	if rc == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(rc, 4096))
	_ = rc.Close()
}
