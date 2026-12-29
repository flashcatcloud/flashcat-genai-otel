package experiments

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	flashcatgenai "github.com/flashcatcloud/flashcat-genai-otel/go"
)

// HTTP rules for the platform API (contract §11.3).
const (
	apiPrefix          = "/api/n9e-plus/agentobs/"
	defaultTimeout     = 30 * time.Second
	defaultTokenHeader = "X-User-Token"
	maxResponseBytes   = 64 << 20

	envPlatformURL     = "FLASHCAT_PLATFORM_URL"
	envUserToken       = "FLASHCAT_USER_TOKEN"
	envUserTokenHeader = "FLASHCAT_USER_TOKEN_HEADER"
)

// evaluateTimeout is the timeout of experiment/evaluate: the platform answers within its evaluate_timeout_seconds
// setting (10 to 300 seconds), so the runner waits for the upper limit plus 10 seconds. The platform always times out
// first and a slow evaluation is never retried (and billed) twice.
const evaluateTimeout = 310 * time.Second

// backoff holds the waits before the first, second and third retry. A variable so tests can shorten it.
var backoff = []time.Duration{2 * time.Second, 8 * time.Second, 30 * time.Second}

var retryCodes = map[string]bool{"too_many_requests": true, "backend_error": true}

// Error is returned for platform refusals and for runner errors that stop before or during an experiment: a missing
// platform address or token, a disabled SDK, no tracing. Use errors.As to read Code, Message and Hint.
//
// Platform business errors carry the platform's code (such as evaluator_not_supported, forbidden, already_exists) and
// Details holds the whole error object, including fields specific to a code (such as max for batch_too_large).
// Runner-side codes are missing_config, sdk_disabled, no_tracing, empty_dataset, bad_response, network_error and
// http_<status>. Authentication, license and permission failures reported in the response's err field have no code.
type Error struct {
	Code    string
	Message string
	Hint    string
	Details map[string]any
}

func (e *Error) Error() string {
	s := e.Message
	if e.Code != "" {
		s = e.Code + ": " + e.Message
	}
	if e.Hint != "" {
		s += " (hint: " + e.Hint + ")"
	}
	return s
}

// client holds the base URL and the token. It never logs or formats the token.
type client struct {
	base   string
	token  string
	header string
	http   *http.Client
}

func envValue(name string) string { return strings.TrimSpace(os.Getenv(name)) }

// newClientFromEnv reads FLASHCAT_PLATFORM_URL and FLASHCAT_USER_TOKEN and fails before any request when one is missing.
func newClientFromEnv() (*client, error) {
	var missing []string
	for _, n := range []string{envPlatformURL, envUserToken} {
		if envValue(n) == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return nil, &Error{Code: "missing_config", Message: strings.Join(missing, " and ") + " not set: experiments need the " +
			"platform address and a personal token (create one under the account settings; token authentication must be " +
			"enabled on the platform)"}
	}
	base := envValue(envPlatformURL)
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, &Error{Code: "missing_config", Message: envPlatformURL + " must be a full http(s) URL"}
	}
	header := envValue(envUserTokenHeader)
	if header == "" {
		header = defaultTokenHeader
	}
	return &client{base: strings.TrimRight(base, "/"), token: envValue(envUserToken), header: header, http: &http.Client{}}, nil
}

type callOpts struct {
	timeout time.Duration // Per attempt; defaultTimeout when zero.
	noRetry bool          // Fail at once on retryable errors too (callers that poll anyway).
}

// call POSTs body to path and decodes dat into out (when out is not nil). too_many_requests, backend_error, network
// errors and HTTP 5xx are retried after each backoff step; any other error fails at once.
func (c *client) call(ctx context.Context, path string, body any, out any, o callOpts) error {
	payload, err := marshalJSON(body)
	if err != nil {
		return fmt.Errorf("experiments: %s: encode request: %w", path, err)
	}
	timeout := o.timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	for attempt := 0; ; attempt++ {
		dat, retry, err := c.once(ctx, path, payload, timeout)
		if err == nil {
			if out == nil || len(dat) == 0 {
				return nil
			}
			if err := json.Unmarshal(dat, out); err != nil {
				return &Error{Code: "bad_response", Message: fmt.Sprintf("%s: unexpected response: %v", path, err)}
			}
			return nil
		}
		if !retry || o.noRetry || attempt >= len(backoff) || ctx.Err() != nil {
			return err
		}
		if sleepCtx(ctx, backoff[attempt]) != nil {
			return err
		}
	}
}

func (c *client) once(ctx context.Context, path string, payload []byte, timeout time.Duration) (json.RawMessage, bool, error) {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, c.base+apiPrefix+path, bytes.NewReader(payload))
	if err != nil {
		return nil, false, &Error{Code: "missing_config", Message: fmt.Sprintf("%s: bad platform URL: %v", path, err)}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "flashcat-genai-otel-go/"+flashcatgenai.Version)
	req.Header.Set(c.header, c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, fmt.Errorf("experiments: %s: %w", path, context.Cause(ctx))
		}
		var ue interface{ Unwrap() error }
		reason := err
		if errors.As(err, &ue) && ue.Unwrap() != nil {
			reason = ue.Unwrap() // Drop the URL from *url.Error; the message stays short and never holds headers.
		}
		return nil, true, &Error{Code: "network_error", Message: fmt.Sprintf("%s: network error: %v", path, reason)}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode >= 400 {
		msg := errText(raw)
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		e := &Error{Code: fmt.Sprintf("http_%d", resp.StatusCode), Message: strings.TrimSpace(fmt.Sprintf("%s: HTTP %d %s", path, resp.StatusCode, msg))}
		return nil, resp.StatusCode >= 500, e
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false, &Error{Code: "bad_response", Message: path + ": response is not a JSON object"}
	}
	var env struct {
		Dat json.RawMessage `json:"dat"`
		Err string          `json:"err"`
	}
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return nil, false, &Error{Code: "bad_response", Message: path + ": response is not JSON"}
	}
	if env.Err != "" {
		return nil, false, &Error{Message: path + ": " + env.Err}
	}
	if d := bytes.TrimSpace(env.Dat); len(d) > 0 && d[0] == '{' {
		var de struct {
			Error map[string]any `json:"error"`
		}
		if json.Unmarshal(d, &de) == nil && de.Error != nil {
			if code := stringOf(de.Error["code"]); code != "" {
				e := &Error{Code: code, Message: stringOf(de.Error["message"]), Hint: stringOf(de.Error["hint"]), Details: de.Error}
				return nil, retryCodes[code], e
			}
		}
	}
	if bytes.Equal(bytes.TrimSpace(env.Dat), []byte("null")) {
		return nil, false, nil
	}
	return env.Dat, false, nil
}

// errText returns the err field of an error response, or the start of its body.
func errText(raw []byte) string {
	var p struct {
		Err string `json:"err"`
	}
	if json.Unmarshal(raw, &p) == nil && p.Err != "" {
		return p.Err
	}
	return truncRunes(strings.TrimSpace(string(raw)), 200)
}

// retryableError reports whether err is one the client would retry (rate limits, platform errors, network, 5xx).
func retryableError(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	return retryCodes[e.Code] || e.Code == "network_error" || strings.HasPrefix(e.Code, "http_5")
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// marshalJSON encodes v without escaping <, > and & (like the platform's normalized JSON).
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func stringOf(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

// truncRunes keeps at most n characters.
func truncRunes(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}
