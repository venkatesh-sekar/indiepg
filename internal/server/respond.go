package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"unicode"

	"github.com/venkatesh-sekar/indiepg/internal/core"
	"github.com/venkatesh-sekar/indiepg/internal/dbadmin"
	"github.com/venkatesh-sekar/indiepg/internal/oplock"
)

// genericInternalMessage is the safe, fixed client-facing message used whenever
// an error is not a typed panel error. Raw error text is never placed in the
// wire payload for these; it is kept to server-side logs only so an unexpected
// internal failure cannot leak connection strings, SQL fragments, file paths,
// or other sensitive detail to the SPA.
const genericInternalMessage = "internal server error"

// apiError is the JSON error envelope returned for any failed request. The
// stable Code lets the SPA branch on the kind of failure (e.g. render a
// typed-name confirm dialog for a safety error, or a login form for an auth
// error) without string-matching messages.
type apiError struct {
	Code    core.Code      `json:"code"`
	Message string         `json:"message"`
	Hint    string         `json:"hint,omitempty"`
	Details map[string]any `json:"details,omitempty"`
	// Operation and RequiredFlags are populated for safety errors so the SPA
	// knows what confirmation is required to proceed. Expected carries the exact
	// value the operator must type for a typed-name confirmation.
	Operation     string   `json:"operation,omitempty"`
	RequiredFlags []string `json:"required_flags,omitempty"`
	Expected      string   `json:"expected,omitempty"`
	// Ownership fields are populated for ownership conflicts (HARD STOP) so the
	// SPA can render the actionable "owned by panel X" message and an Adopt
	// affordance when the owner looks abandoned.
	Owner *ownerDetail `json:"owner,omitempty"`
}

// ownerDetail mirrors the actionable fields of a core.OwnershipError.
type ownerDetail struct {
	OwnerID   string `json:"owner_id"`
	OwnerHost string `json:"owner_host"`
	LastSeen  string `json:"last_seen"`
	Adoptable bool   `json:"adoptable"`
}

// envelope wraps a successful payload under {"data": ...} so the SPA reads a
// consistent shape across endpoints.
type envelope struct {
	Data any `json:"data,omitempty"`
}

// statusForCode maps a stable core.Code to an HTTP status. Unknown codes and
// internal errors map to 500; this is the single place HTTP status is decided.
func statusForCode(code core.Code) int {
	switch code {
	case core.CodeValidation:
		return http.StatusBadRequest
	case core.CodeAuth:
		return http.StatusUnauthorized
	case core.CodeLocked:
		return http.StatusTooManyRequests
	case core.CodeSafety, core.CodeOwnership:
		return http.StatusConflict
	case core.CodeNotFound:
		return http.StatusNotFound
	case core.CodeConflict, oplock.CodeBusy, dbadmin.CodeInProgress:
		return http.StatusConflict
	case core.CodeExec, core.CodeInternal:
		return http.StatusInternalServerError
	case "":
		return http.StatusOK
	default:
		return http.StatusInternalServerError
	}
}

// writeJSON serializes v as JSON with the given status. Encoding failures are
// logged by the caller's recovery path; here we best-effort write a 500.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if v == nil {
		return
	}
	enc := json.NewEncoder(w)
	_ = enc.Encode(v)
}

// writeData writes a 2xx JSON success envelope.
func writeData(w http.ResponseWriter, status int, data any) {
	writeJSON(w, status, envelope{Data: data})
}

// writeError renders any error as the JSON apiError envelope with the HTTP
// status derived from its stable code. Non-panel errors are normalized to a
// generic internal error and their raw text never reaches the client payload.
func writeError(w http.ResponseWriter, err error) {
	ae, status := toAPIError(err)
	writeJSON(w, status, ae)
}

// toAPIError converts any error into the wire shape plus its HTTP status. It
// understands the three typed error shapes from core (Error, SafetyError,
// OwnershipError) and extracts their actionable fields.
func toAPIError(err error) (apiError, int) {
	if err == nil {
		return apiError{Code: core.CodeInternal, Message: "nil error"}, http.StatusInternalServerError
	}

	code := core.CodeOf(err)

	// Safe-by-default: the client Message is only ever built from a typed panel
	// error's curated Message. For any other error the payload carries a fixed
	// generic string and the raw text is confined to the server-side log, so an
	// unexpected internal failure cannot leak sensitive detail to the SPA.
	out := apiError{Code: code, Message: genericInternalMessage}

	if pe, ok := core.AsError(err); ok {
		out.Message = pe.Message
		out.Hint = pe.Hint
		out.Details = pe.Details
	} else {
		slog.Error("non-panel error normalized to internal", "err", err.Error())
	}

	var se *core.SafetyError
	if errors.As(err, &se) {
		out.Operation = se.Operation
		out.RequiredFlags = se.RequiredFlags
		out.Expected = se.Expected
	}

	var oe *core.OwnershipError
	if errors.As(err, &oe) {
		out.Owner = &ownerDetail{
			OwnerID:   oe.OwnerID,
			OwnerHost: oe.OwnerHost,
			LastSeen:  oe.LastSeen,
			Adoptable: oe.Adoptable,
		}
	}

	return out, statusForCode(code)
}

// decodeJSON reads and strictly decodes a JSON request body into dst, rejecting
// unknown fields and oversized bodies. It returns a CodeValidation error on
// malformed input.
func decodeJSON(r *http.Request, dst any, maxBytes int64) error {
	body, err := readBody(r, maxBytes)
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return core.ValidationError("empty request body")
	}
	return decodeBody(body, dst)
}

// decodeJSONOptional is decodeJSON for endpoints whose body is OPTIONAL: an empty
// body (zero bytes) leaves dst at its zero value and is NOT an error, while a
// present body is decoded and validated exactly like decodeJSON. It is used by
// POSTs that carry an optional confirmation token (drop-off Start) so a bodyless
// call — a retry, an idempotent client — still works, while an overwrite Start can
// supply the typed-name confirm.
func decodeJSONOptional(r *http.Request, dst any, maxBytes int64) error {
	body, err := readBody(r, maxBytes)
	if err != nil || len(body) == 0 {
		return err
	}
	return decodeBody(body, dst)
}

func readBody(r *http.Request, maxBytes int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	r.Body = http.MaxBytesReader(nil, r.Body, maxBytes)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, core.ValidationError("invalid JSON body").Wrap(err)
	}
	return bytes.TrimSpace(body), nil
}

func decodeBody(body []byte, dst any) error {
	// This also refuses anything that follows the request, and absurd nesting.
	if err := json.Unmarshal(body, new(json.RawMessage)); err != nil {
		return core.ValidationError("invalid JSON body").Wrap(err)
	}
	if err := checkFieldsOnce(json.NewDecoder(bytes.NewReader(body))); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return core.ValidationError("invalid JSON body").Wrap(err)
	}
	return nil
}

// checkFieldsOnce refuses an object that names a field twice: encoding/json would
// silently take the last one, and it does not tell upper-case from lower-case names.
func checkFieldsOnce(dec *json.Decoder) error {
	invalid := func(err error) error { return core.ValidationError("invalid JSON body").Wrap(err) }
	dec.UseNumber() // a number is judged by the field it is for, not here
	tok, err := dec.Token()
	if err != nil {
		return invalid(err)
	}
	open, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	var seen map[string]bool
	if open == '{' {
		seen = map[string]bool{}
	}
	for dec.More() {
		if seen != nil {
			tok, err := dec.Token()
			if err != nil {
				return invalid(err)
			}
			name, _ := tok.(string)
			if seen[foldName(name)] {
				return core.ValidationError("invalid JSON body: the field %q is there twice", name)
			}
			seen[foldName(name)] = true
		}
		if err := checkFieldsOnce(dec); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil { // the closing bracket
		return invalid(err)
	}
	return nil
}

// foldName gives names that encoding/json takes for the same field the same form.
func foldName(name string) string {
	return strings.Map(func(r rune) rune {
		for {
			next := unicode.SimpleFold(r)
			if next <= r {
				return next
			}
			r = next
		}
	}, name)
}
