package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/venkatesh-sekar/indiepg/internal/alert"
	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/store"
)

// alertChannelsConfigKey is the fixed config KV key under which the list of
// notification channels is persisted as a JSON-encoded []alertChannelConfig.
// There is no typed channel model in the store, so the handler owns the schema.
const alertChannelsConfigKey = "alerts.channels"

// alertTestClientTimeout bounds the synthetic test-notification request so a
// hung collector cannot block the handler indefinitely.
const alertTestClientTimeout = 10 * time.Second
const alertHistoryLimit = 100

var supportedAlertChannelKinds = map[string]bool{
	"pushover": true,
	"webhook":  true,
	"slack":    true,
	"discord":  true,
	"telegram": true,
	"email":    true,
}

// alertChannelConfig is one notification channel as stored and exposed to the
// SPA. Tokens are kept as-is: this is single-admin local state. The kind
// discriminates which credential fields are meaningful.
type alertChannelConfig struct {
	Kind             string `json:"kind"` // pushover | webhook | slack | discord | telegram | email
	Enabled          bool   `json:"enabled"`
	PushoverToken    string `json:"pushover_token,omitempty"`
	PushoverUser     string `json:"pushover_user,omitempty"`
	WebhookURL       string `json:"webhook_url,omitempty"`
	TelegramBotToken string `json:"telegram_bot_token,omitempty"`
	TelegramChatID   string `json:"telegram_chat_id,omitempty"`
	EmailSMTPHost    string `json:"email_smtp_host,omitempty"`
	EmailSMTPPort    int    `json:"email_smtp_port,omitempty"`
	EmailUsername    string `json:"email_username,omitempty"`
	EmailPassword    string `json:"email_password,omitempty"`
	EmailFrom        string `json:"email_from,omitempty"`
	EmailTo          string `json:"email_to,omitempty"`
}

// String renders the channel with its credentials — the Pushover application
// token and the webhook URL (which may itself embed a secret) — replaced by the
// redaction marker, the same two fields maskAlertChannels strips before the API
// echoes a channel back. This keeps a stored notification secret from leaking
// through a log line, an error string, or any fmt verb. PushoverUser is a
// non-secret user/group key (the mask keeps it), so it stays visible.
func (c alertChannelConfig) String() string {
	return fmt.Sprintf(
		"alertChannelConfig{Kind:%q Enabled:%t PushoverToken:%s PushoverUser:%q WebhookURL:%s TelegramBotToken:%s TelegramChatID:%q EmailSMTPHost:%q EmailSMTPPort:%d EmailUsername:%q EmailPassword:%s EmailFrom:%q EmailTo:%q}",
		c.Kind, c.Enabled, core.Redact(c.PushoverToken), c.PushoverUser, core.Redact(c.WebhookURL),
		core.Redact(c.TelegramBotToken), c.TelegramChatID, c.EmailSMTPHost, c.EmailSMTPPort,
		c.EmailUsername, core.Redact(c.EmailPassword), c.EmailFrom, c.EmailTo,
	)
}

// LogValue makes alertChannelConfig an slog.LogValuer so structured logging
// renders the redacted String() form rather than reflecting into the raw
// credential fields.
func (c alertChannelConfig) LogValue() slog.Value { return slog.StringValue(c.String()) }

// GoString makes alertChannelConfig an fmt.GoStringer so even the %#v Go-syntax
// verb — which bypasses String() — renders the redacted form rather than the
// raw Pushover token and webhook URL.
func (c alertChannelConfig) GoString() string { return c.String() }

// alertRuleResponse is the wire shape for a single rule. Durations are exposed
// in whole seconds (matching the stored definition), and the evaluation state
// columns from the persisted record are surfaced read-only for the UI.
type alertRuleResponse struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Metric          string  `json:"metric"`
	Op              string  `json:"op"`
	Threshold       float64 `json:"threshold"`
	Severity        string  `json:"severity"`
	ForSeconds      int64   `json:"for_seconds"`
	CooldownSeconds int64   `json:"cooldown_seconds"`
	Enabled         bool    `json:"enabled"`
	State           string  `json:"state,omitempty"`
	LastFiredAt     *string `json:"last_fired_at,omitempty"`
	LastEvalAt      *string `json:"last_eval_at,omitempty"`
}

// alertsConfigResponse is the aggregate payload for GET /alerts.
type alertsConfigResponse struct {
	Channels []alertChannelConfig       `json:"channels"`
	Rules    []alertRuleResponse        `json:"rules"`
	History  []store.AlertHistoryRecord `json:"history"`
}

// alertRuleRequest is the inbound shape for PUT /alerts/rules. Durations arrive
// as whole seconds, which the handler converts to the time.Duration fields on
// alert.Rule.
type alertRuleRequest struct {
	ID              string  `json:"id"`
	Name            string  `json:"name"`
	Metric          string  `json:"metric"`
	Op              string  `json:"op"`
	Threshold       float64 `json:"threshold"`
	Severity        string  `json:"severity"`
	ForSeconds      int64   `json:"for_seconds"`
	CooldownSeconds int64   `json:"cooldown_seconds"`
	Enabled         bool    `json:"enabled"`
}

// alertTestChannelRequest is the inbound shape for POST /alerts/channels/test.
type alertTestChannelRequest struct {
	Kind string `json:"kind"`
}

// handleGetAlerts returns the full alerting configuration: the configured
// notification channels and every persisted rule with its evaluation state.
// Read-only, so it does not audit.
func (s *Server) handleGetAlerts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	channels, err := s.loadAlertChannels(r)
	if err != nil {
		writeError(w, err)
		return
	}

	records, err := s.store.ListAlerts(ctx)
	if err != nil {
		writeError(w, err)
		return
	}

	rules := make([]alertRuleResponse, 0, len(records))
	for _, rec := range records {
		rule, err := alert.RuleFromRecord(rec)
		if err != nil {
			writeError(w, err)
			return
		}
		rules = append(rules, alertRuleToResponse(rule, rec))
	}

	history, err := s.store.ListAlertHistory(ctx, alertHistoryLimit)
	if err != nil {
		writeError(w, err)
		return
	}

	writeData(w, http.StatusOK, alertsConfigResponse{
		Channels: maskAlertChannels(channels),
		Rules:    rules,
		History:  history,
	})
}

// maskAlertChannels strips credential values (Pushover token, webhook URL) from
// the channel list before it is sent to the client. The fields are write-only:
// the panel keeps them in the store but never echoes them back, so a saved
// secret cannot leak via GET /alerts. Enabled + kind + pushover_user remain so
// the UI can still show that a channel is configured.
func maskAlertChannels(in []alertChannelConfig) []alertChannelConfig {
	out := make([]alertChannelConfig, len(in))
	for i, c := range in {
		c.PushoverToken = ""
		c.WebhookURL = ""
		c.TelegramBotToken = ""
		c.EmailPassword = ""
		out[i] = c
	}
	return out
}

func preserveAlertChannelSecrets(next, prev alertChannelConfig) alertChannelConfig {
	if next.PushoverToken == "" {
		next.PushoverToken = prev.PushoverToken
	}
	if next.WebhookURL == "" {
		next.WebhookURL = prev.WebhookURL
	}
	if next.TelegramBotToken == "" {
		next.TelegramBotToken = prev.TelegramBotToken
	}
	if next.EmailPassword == "" {
		next.EmailPassword = prev.EmailPassword
	}
	return next
}

func validateAlertChannel(c alertChannelConfig) error {
	if !supportedAlertChannelKinds[c.Kind] {
		return core.ValidationError("unsupported alert channel kind %q", c.Kind)
	}
	if !c.Enabled {
		return nil
	}
	switch c.Kind {
	case "pushover":
		if c.PushoverToken == "" || c.PushoverUser == "" {
			return core.ValidationError("pushover channel requires an application token and user key")
		}
	case "webhook", "slack", "discord":
		if c.WebhookURL == "" {
			return core.ValidationError("%s channel requires a webhook URL", c.Kind)
		}
	case "telegram":
		if c.TelegramBotToken == "" || c.TelegramChatID == "" {
			return core.ValidationError("telegram channel requires a bot token and chat id")
		}
	case "email":
		if c.EmailSMTPHost == "" || c.EmailFrom == "" || c.EmailTo == "" {
			return core.ValidationError("email channel requires an SMTP host, from address, and recipient")
		}
	}
	return nil
}

func alertNotifierForChannel(c alertChannelConfig, client *http.Client) (alert.Notifier, error) {
	if err := validateAlertChannel(c); err != nil {
		return nil, err
	}
	switch c.Kind {
	case "pushover":
		return alert.NewPushover(client, c.PushoverToken, c.PushoverUser), nil
	case "webhook":
		return alert.NewWebhook(client, c.WebhookURL), nil
	case "slack":
		return alert.NewSlack(client, c.WebhookURL), nil
	case "discord":
		return alert.NewDiscord(client, c.WebhookURL), nil
	case "telegram":
		return alert.NewTelegram(client, c.TelegramBotToken, c.TelegramChatID), nil
	case "email":
		return alert.NewEmail(c.EmailSMTPHost, c.EmailSMTPPort, c.EmailUsername, c.EmailPassword, c.EmailFrom, c.EmailTo), nil
	default:
		return nil, core.ValidationError("unsupported alert channel kind %q", c.Kind)
	}
}

// handleSaveAlertRule upserts a single alert rule. The seconds-based durations
// from the request are mapped onto the rule's time.Duration fields, validated,
// serialized to a record, and persisted.
func (s *Server) handleSaveAlertRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req alertRuleRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	rule := alert.Rule{
		ID:        req.ID,
		Name:      req.Name,
		Metric:    req.Metric,
		Op:        alert.Op(req.Op),
		Threshold: req.Threshold,
		Severity:  alert.Severity(req.Severity),
		For:       time.Duration(req.ForSeconds) * time.Second,
		Cooldown:  time.Duration(req.CooldownSeconds) * time.Second,
		Enabled:   req.Enabled,
	}

	// PUT /alerts/rules is save-or-create: a new rule from the UI arrives with no
	// id (it has none to send yet), an edit carries the existing one. Mint a stable
	// id for the new case so the upsert inserts rather than failing validation. The
	// id is an opaque store key (the UI keys on name), so a UUID is fine; the
	// built-in DefaultRules keep their human-readable slugs untouched.
	if rule.ID == "" {
		rule.ID = uuid.NewString()
	}

	if err := rule.Validate(); err != nil {
		writeError(w, err)
		return
	}

	// Reject a metric the engine cannot resolve: such a rule is skipped every eval
	// cycle and silently never fires. Fail loudly here rather than persist a dead
	// rule. (Validate stays metric-agnostic so reading a legacy stored rule never
	// breaks the whole alerts list.)
	if !alert.MetricKnown(rule.Metric) {
		writeError(w, core.ValidationError("unknown metric %q", rule.Metric))
		return
	}

	rec, err := rule.ToRecord()
	if err != nil {
		writeError(w, err)
		return
	}

	if err := s.store.UpsertAlert(ctx, rec); err != nil {
		s.audit(ctx, "save_alert_rule", rule.ID, "failure", "save alert rule "+rule.Name, core.CodeOf(err))
		writeError(w, err)
		return
	}

	s.audit(ctx, "save_alert_rule", rule.ID, "success", "saved alert rule "+rule.Name, "")
	writeData(w, http.StatusOK, core.Ok("alert rule saved"))
}

// handleDeleteAlertRule removes an alert rule by id. Deleting a missing rule is
// not an error (the store treats it idempotently).
func (s *Server) handleDeleteAlertRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	id := chi.URLParam(r, "id")
	if id == "" {
		writeError(w, core.ValidationError("alert rule id is required"))
		return
	}

	if err := s.store.DeleteAlert(ctx, id); err != nil {
		s.audit(ctx, "delete_alert_rule", id, "failure", "delete alert rule "+id, core.CodeOf(err))
		writeError(w, err)
		return
	}

	s.audit(ctx, "delete_alert_rule", id, "success", "deleted alert rule "+id, "")
	writeData(w, http.StatusOK, core.Ok("alert rule deleted"))
}

// handleSaveAlertChannel upserts one notification channel into the persisted
// channel list, keyed by kind. Existing channels of the same kind are replaced.
func (s *Server) handleSaveAlertChannel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req alertChannelConfig
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	if !supportedAlertChannelKinds[req.Kind] {
		writeError(w, core.ValidationError("unsupported alert channel kind %q", req.Kind))
		return
	}

	channels, err := s.loadAlertChannels(r)
	if err != nil {
		writeError(w, err)
		return
	}

	replaced := false
	for i := range channels {
		if channels[i].Kind == req.Kind {
			// Honor the write-only/masked-secret contract: GET /alerts blanks
			// credential fields (maskAlertChannels), so an edit that
			// doesn't re-type the secret arrives blank and MEANS "keep the stored
			// one". Overwriting with the empty value would silently wipe a working
			// channel's credentials — the channel keeps showing "Configured" while
			// every real alert (backup failed, disk full) fails to send. Preserve
			// the stored secret whenever the incoming value is blank.
			req = preserveAlertChannelSecrets(req, channels[i])
			channels[i] = req
			replaced = true
			break
		}
	}
	if !replaced {
		channels = append(channels, req)
	}

	if err := validateAlertChannel(req); err != nil {
		writeError(w, err)
		return
	}

	raw, err := json.Marshal(channels)
	if err != nil {
		writeError(w, core.InternalError("marshal alert channels").Wrap(err))
		return
	}

	if err := s.store.SetConfig(ctx, alertChannelsConfigKey, string(raw)); err != nil {
		s.audit(ctx, "save_alert_channel", req.Kind, "failure", "save alert channel "+req.Kind, core.CodeOf(err))
		writeError(w, err)
		return
	}

	s.audit(ctx, "save_alert_channel", req.Kind, "success", "saved alert channel "+req.Kind, "")
	writeData(w, http.StatusOK, core.Ok("alert channel saved"))
}

// handleTestAlertChannel sends a synthetic test notification through the saved
// channel of the requested kind, so the operator can confirm it is wired up.
func (s *Server) handleTestAlertChannel(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var req alertTestChannelRequest
	if err := decodeJSON(r, &req, maxBodyBytes); err != nil {
		writeError(w, err)
		return
	}

	if !supportedAlertChannelKinds[req.Kind] {
		writeError(w, core.ValidationError("unsupported alert channel kind %q", req.Kind))
		return
	}

	channels, err := s.loadAlertChannels(r)
	if err != nil {
		writeError(w, err)
		return
	}

	var ch *alertChannelConfig
	for i := range channels {
		if channels[i].Kind == req.Kind {
			ch = &channels[i]
			break
		}
	}
	if ch == nil {
		err := core.NotFoundError("no %q alert channel is configured", req.Kind)
		s.audit(ctx, "test_alert_channel", req.Kind, "failure", "test alert channel "+req.Kind, core.CodeOf(err))
		writeError(w, err)
		return
	}

	client := &http.Client{Timeout: alertTestClientTimeout}
	notifier, err := alertNotifierForChannel(*ch, client)
	if err != nil {
		s.audit(ctx, "test_alert_channel", req.Kind, "failure", "test alert channel "+req.Kind, core.CodeOf(err))
		writeError(w, err)
		return
	}

	if err := notifier.SendTest(ctx); err != nil {
		s.recordAlertHistory(ctx, store.AlertHistoryRecord{
			TS:      time.Now().UTC(),
			State:   "test",
			Message: "test notification failed",
			Channel: req.Kind,
			Result:  "failed",
			Error:   alertHistoryError(err),
		})
		s.audit(ctx, "test_alert_channel", req.Kind, "failure", "test alert channel "+req.Kind, core.CodeOf(err))
		writeError(w, err)
		return
	}

	s.recordAlertHistory(ctx, store.AlertHistoryRecord{
		TS:      time.Now().UTC(),
		State:   "test",
		Message: "test notification sent",
		Channel: req.Kind,
		Result:  "sent",
	})
	s.audit(ctx, "test_alert_channel", req.Kind, "success", "tested alert channel "+req.Kind, "")
	writeData(w, http.StatusOK, core.Ok("test notification sent"))
}

// loadAlertChannels reads and decodes the persisted channel list for a request.
// It is a thin wrapper over loadAlertChannelsCtx using the request context.
func (s *Server) loadAlertChannels(r *http.Request) ([]alertChannelConfig, error) {
	return s.loadAlertChannelsCtx(r.Context())
}

// loadAlertChannelsCtx reads and decodes the persisted channel list. A missing
// config key is normal (no channels configured yet) and yields a non-nil empty
// slice so the JSON response is [] rather than null. The ctx variant is what the
// background alert dispatcher uses, which has no *http.Request.
func (s *Server) loadAlertChannelsCtx(ctx context.Context) ([]alertChannelConfig, error) {
	raw, err := s.store.GetConfig(ctx, alertChannelsConfigKey)
	if err != nil {
		if core.CodeOf(err) == core.CodeNotFound {
			return []alertChannelConfig{}, nil
		}
		return nil, err
	}
	var channels []alertChannelConfig
	if err := json.Unmarshal([]byte(raw), &channels); err != nil {
		return nil, core.InternalError("decode stored alert channels").Wrap(err)
	}
	if channels == nil {
		channels = []alertChannelConfig{}
	}
	return channels, nil
}

// alertRuleToResponse projects a rule plus its persisted record into the wire
// shape, surfacing the read-only evaluation state columns when present.
func alertRuleToResponse(rule alert.Rule, rec store.AlertRecord) alertRuleResponse {
	resp := alertRuleResponse{
		ID:              rule.ID,
		Name:            rule.Name,
		Metric:          rule.Metric,
		Op:              string(rule.Op),
		Threshold:       rule.Threshold,
		Severity:        string(rule.Severity),
		ForSeconds:      int64(rule.For / time.Second),
		CooldownSeconds: int64(rule.Cooldown / time.Second),
		Enabled:         rule.Enabled,
		State:           rec.State,
	}
	if rec.LastFiredAt != nil {
		s := rec.LastFiredAt.UTC().Format(time.RFC3339)
		resp.LastFiredAt = &s
	}
	if rec.LastEvalAt != nil {
		s := rec.LastEvalAt.UTC().Format(time.RFC3339)
		resp.LastEvalAt = &s
	}
	return resp
}
