package scm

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

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// HTTPError is an error answer of an SCM API (SCM-11: method, URL, status code and the SCM's message).
type HTTPError struct {
	Method     string
	URL        string
	StatusCode int
	Status     string
	Message    string
	Body       []byte
}

func (e *HTTPError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.StatusCode)
	}
	return fmt.Sprintf("%s %s: %d %s", e.Method, e.URL, e.StatusCode, msg)
}

// errorMessage extracts a readable message from an error body.
func errorMessage(body []byte) string {
	var m map[string]any
	if json.Unmarshal(body, &m) == nil {
		var parts []string
		if s, ok := m["message"].(string); ok && s != "" {
			parts = append(parts, s)
		} else if mm, ok := m["message"]; ok && mm != nil {
			b, _ := json.Marshal(mm)
			parts = append(parts, string(b))
		}
		if s, ok := m["error"].(string); ok && s != "" {
			parts = append(parts, s)
		} else if em, ok := m["error"].(map[string]any); ok {
			if s, ok := em["message"].(string); ok {
				parts = append(parts, s)
			}
		}
		if errs, ok := m["errors"].([]any); ok {
			for _, e := range errs {
				switch v := e.(type) {
				case string:
					parts = append(parts, v)
				case map[string]any:
					if s, ok := v["message"].(string); ok && s != "" {
						parts = append(parts, s)
					} else if s, ok := v["code"].(string); ok && s != "" {
						parts = append(parts, s)
					}
				}
			}
		}
		if len(parts) > 0 {
			return strings.Join(parts, ": ")
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 500 {
		s = s[:500] + "..."
	}
	return s
}

// httpClient is a small JSON-over-HTTPS client shared by the providers.
type httpClient struct {
	hc      *http.Client
	headers map[string]string
	// auth sets credentials on each request (may fetch a token).
	auth func(ctx context.Context, req *http.Request) error
}

func newHTTPClient(rt *core.Runtime, timeout time.Duration) *http.Client {
	if rt == nil {
		return &http.Client{Timeout: timeout}
	}
	return rt.HTTPClient(timeout)
}

// response is a completed exchange.
type response struct {
	StatusCode int
	Status     string
	Header     http.Header
	Body       []byte
}

// do sends a request. body nil = no body; []byte = raw JSON; anything else is JSON-encoded. Transport errors are
// returned as errors; any HTTP status is returned as a response.
func (c *httpClient) do(ctx context.Context, method, u string, body any) (*response, error) {
	var rd io.Reader
	hasBody := false
	switch b := body.(type) {
	case nil:
	case []byte:
		rd, hasBody = bytes.NewReader(b), true
	default:
		buf, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		rd, hasBody = bytes.NewReader(buf), true
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.auth != nil {
		if err := c.auth(ctx, req); err != nil {
			return nil, err
		}
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, redact(u), err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, redact(u), err)
	}
	return &response{StatusCode: resp.StatusCode, Status: resp.Status, Header: resp.Header, Body: data}, nil
}

func redact(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return u
	}
	p.User = nil
	return p.String()
}

// call sends a request and fails with an HTTPError unless the status is one of ok (default: any 2xx). out, when
// non-nil, receives the JSON body.
func (c *httpClient) call(ctx context.Context, method, u string, body, out any, ok ...int) (*response, error) {
	resp, err := c.do(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if !statusOK(resp.StatusCode, ok) {
		return resp, httpErr(method, u, resp)
	}
	if out != nil && len(bytes.TrimSpace(resp.Body)) > 0 {
		if err := json.Unmarshal(resp.Body, out); err != nil {
			return resp, fmt.Errorf("%s %s: failed to decode response: %w", method, redact(u), err)
		}
	}
	return resp, nil
}

func statusOK(code int, ok []int) bool {
	if len(ok) == 0 {
		return code >= 200 && code < 300
	}
	for _, c := range ok {
		if c == code {
			return true
		}
	}
	return false
}

func httpErr(method, u string, resp *response) *HTTPError {
	return &HTTPError{Method: method, URL: redact(u), StatusCode: resp.StatusCode, Status: resp.Status,
		Message: errorMessage(resp.Body), Body: resp.Body}
}

// isStatus reports whether err is an HTTPError with the given status.
func isStatus(err error, code int) bool {
	he, ok := err.(*HTTPError)
	return ok && he.StatusCode == code
}

// seg escapes one path segment (SCM-15).
func seg(s string) string { return url.PathEscape(s) }

// nextLink returns the rel="next" URL of a Link header, or "".
func nextLink(h http.Header) string {
	for _, v := range h.Values("Link") {
		for _, part := range strings.Split(v, ",") {
			part = strings.TrimSpace(part)
			if !strings.Contains(part, `rel="next"`) && !strings.Contains(part, "rel=next") {
				continue
			}
			if i, j := strings.Index(part, "<"), strings.Index(part, ">"); i >= 0 && j > i {
				return part[i+1 : j]
			}
		}
	}
	return ""
}

// resolveRef resolves a possibly relative next-page URL against base.
func resolveRef(base, ref string) string {
	b, err := url.Parse(base)
	if err != nil {
		return ref
	}
	r, err := url.Parse(ref)
	if err != nil {
		return ref
	}
	return b.ResolveReference(r).String()
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999-0700", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// jsonID renders a JSON number or string ID as a decimal string.
type jsonID string

func (j *jsonID) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "null" {
		*j = ""
		return nil
	}
	if strings.HasPrefix(s, `"`) {
		var str string
		if err := json.Unmarshal(b, &str); err != nil {
			return err
		}
		*j = jsonID(str)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	if i, err := n.Int64(); err == nil {
		*j = jsonID(fmt.Sprintf("%d", i))
		return nil
	}
	*j = jsonID(n.String())
	return nil
}
