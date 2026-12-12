package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client is a thin wrapper over the StackBlaze REST API. Auth is a bearer API
// token (sb_pat_..., or a legacy kbr_pat_...). The API has no version prefix, so paths are plain
// /api/... routes.
type Client struct {
	endpoint string
	token    string
	http     *http.Client
}

func NewClient(endpoint, token string) *Client {
	return &Client{
		endpoint: strings.TrimRight(endpoint, "/"),
		token:    token,
		http:     &http.Client{Timeout: 60 * time.Second},
	}
}

type apiError struct {
	Status int
	Body   string
}

func (e *apiError) Error() string {
	msg := e.Body
	// Surface the server's { "message": ... } when present.
	var parsed struct {
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal([]byte(e.Body), &parsed) == nil && len(parsed.Message) > 0 {
		// A string, or (validation errors) a list of strings.
		var one string
		var many []string
		switch {
		case json.Unmarshal(parsed.Message, &one) == nil:
			msg = one
		case json.Unmarshal(parsed.Message, &many) == nil:
			msg = strings.Join(many, "; ")
		default:
			msg = string(parsed.Message)
		}
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, msg)
}

// IsNotFound reports whether err is a 404 from the API.
func IsNotFound(err error) bool {
	var e *apiError
	if as, ok := err.(*apiError); ok {
		e = as
	}
	return e != nil && e.Status == http.StatusNotFound
}

func (c *Client) do(method, p string, body, out interface{}) error {
	return c.doCtx(context.Background(), method, p, body, out)
}

// Retry of the API's transient write conflict. A pipeline or app write that
// races another write to the same object (e.g. two pipeline applies a
// moment apart) gets 409 {"code":"CONFLICT","message":"... the object has
// been modified since it was read; nothing was written"}; the same request a
// second or two later succeeds. Other 409s (PHASE_NAMESPACE_NOT_EMPTY,
// ADDON_REMOVAL_REQUIRES_CONFIRM, add-on still in use, ...) are answers, not
// races, and are returned at once.
var (
	conflictAttempts = 4
	conflictBackoff  = 1500 * time.Millisecond
)

// isTransientConflict reports a 409 the server says wrote nothing because
// the object changed under it.
func isTransientConflict(err error) bool {
	ae, ok := err.(*apiError)
	if !ok || ae.Status != http.StatusConflict {
		return false
	}
	var body struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal([]byte(ae.Body), &body)
	return body.Code == "CONFLICT" || strings.Contains(body.Message, "modified since it was read")
}

// doCtx sends one request; writes (anything but GET) are retried on a
// transient 409 CONFLICT with a short backoff, until ctx is done.
func (c *Client) doCtx(ctx context.Context, method, p string, body, out interface{}) error {
	attempts := 1
	if method != http.MethodGet {
		attempts = conflictAttempts
	}
	var err error
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(conflictBackoff):
			}
		}
		err = c.once(ctx, method, p, body, out)
		if !isTransientConflict(err) {
			return err
		}
	}
	return err
}

func (c *Client) once(ctx context.Context, method, p string, body, out interface{}) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint+p, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return &apiError{Status: resp.StatusCode, Body: string(raw)}
	}
	if out != nil && len(raw) > 0 {
		// UseNumber keeps numbers exact for the drift comparison (#8).
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(out); err != nil {
			return fmt.Errorf("decoding response: %w", err)
		}
	}
	return nil
}

// Ping verifies the endpoint is reachable and the token is accepted.
//
// It deliberately does NOT ask whether IaC is enabled: that is a per-project
// flag (pipeline.iacEnabled), and /api/iac/status requires a `pipeline` query
// parameter. At provider-configure time no project is known yet — the
// configuration has not been walked — so there is no org-wide answer to ask
// for. A project with IaC off is rejected by the server when that resource
// applies, with a message naming the project and where to enable it.
func (c *Client) Ping() error {
	var out any
	return c.do(http.MethodGet, "/api/pipelines", nil, &out)
}

// IacEnabled reports whether IaC is enabled for a specific project.
func (c *Client) IacEnabled(pipeline string) (bool, error) {
	var out struct {
		Enabled bool `json:"enabled"`
	}
	p := "/api/iac/status?pipeline=" + url.QueryEscape(pipeline)
	if err := c.do(http.MethodGet, p, nil, &out); err != nil {
		return false, err
	}
	return out.Enabled, nil
}

func escape(s string) string { return url.PathEscape(s) }
