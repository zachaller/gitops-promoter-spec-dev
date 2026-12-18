package webrequest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/scm"
)

// request is a rendered HTTP request (WRCS-43).
type request struct {
	method  string
	url     string
	body    string
	hasBody bool
	headers map[string]string
}

// response is what WRCS-44 gives the success expression.
type response struct {
	StatusCode int
	Body       any
	Headers    map[string][]string
}

func (r *response) asMap() map[string]any {
	return map[string]any{"StatusCode": r.StatusCode, "Body": r.Body, "Headers": r.Headers}
}

var validMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true}

// renderRequest implements WRCS-43.
func renderRequest(spec *v1alpha1.HTTPRequestSpec, d *Data) (*request, error) {
	m := spec.Method
	if spec.MethodTemplate != "" {
		s, err := render(spec.MethodTemplate, d)
		if err != nil {
			return nil, fmt.Errorf("failed to render method template: %w", err)
		}
		m = strings.ToUpper(strings.TrimSpace(s))
	}
	if !validMethods[m] {
		return nil, fmt.Errorf("invalid HTTP method %q (must be one of GET, POST, PUT, PATCH, DELETE)", m)
	}
	u, err := render(spec.URLTemplate, d)
	if err != nil {
		return nil, fmt.Errorf("failed to render URL template: %w", err)
	}
	r := &request{method: m, url: u, headers: map[string]string{}}
	if spec.BodyTemplate != "" {
		b, err := render(spec.BodyTemplate, d)
		if err != nil {
			return nil, fmt.Errorf("failed to render body template: %w", err)
		}
		r.body, r.hasBody = b, true
	}
	for k, v := range spec.HeaderTemplates {
		s, err := render(v, d)
		if err != nil {
			return nil, fmt.Errorf("failed to render header template %q: %w", k, err)
		}
		r.headers[k] = s
	}
	return r, nil
}

// authenticator applies one authentication method (WRCS-60 to WRCS-66).
type authenticator struct {
	apply func(ctx context.Context, req *http.Request) error
	// scm is set for `scm` authentication (WRCS-67 host checks).
	scm scm.HTTPAuth
	// tlsCert / roots are set for `tls`.
	tlsCert *tls.Certificate
	roots   *x509.CertPool
}

func (r *reconciler) secret(ctx context.Context, ns, name string) (map[string][]byte, error) {
	s, err := r.rt.GetSecret(ctx, ns, name)
	if err != nil {
		return nil, fmt.Errorf("failed to get secret %q: %w", name, err)
	}
	if s.Labels[core.LabelWebRequestAccess] != "allowed" {
		return nil, fmt.Errorf("secret %q is not opted in for WebRequestCommitStatus authentication: label it %s=%q", name, core.LabelWebRequestAccess, "allowed")
	}
	return s.Data, nil
}

func need(data map[string][]byte, name string, keys ...string) ([]string, error) {
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		v, ok := data[k]
		if !ok {
			return nil, fmt.Errorf("key %q not found in secret %q", k, name)
		}
		out = append(out, string(v))
	}
	return out, nil
}

func (r *reconciler) authFor(ctx context.Context, w *v1alpha1.WebRequestCommitStatus, ps *v1alpha1.PromotionStrategy) (*authenticator, error) {
	a := w.Spec.HTTPRequest.Authentication
	if a == nil {
		return &authenticator{}, nil
	}
	ns := w.Namespace
	switch {
	case a.Basic != nil:
		name := a.Basic.SecretRef.Name
		data, err := r.secret(ctx, ns, name)
		if err != nil {
			return nil, err
		}
		v, err := need(data, name, "username", "password")
		if err != nil {
			return nil, err
		}
		tok := base64.StdEncoding.EncodeToString([]byte(v[0] + ":" + v[1]))
		return &authenticator{apply: func(_ context.Context, req *http.Request) error {
			req.Header.Set("Authorization", "Basic "+tok)
			return nil
		}}, nil
	case a.Bearer != nil:
		name := a.Bearer.SecretRef.Name
		data, err := r.secret(ctx, ns, name)
		if err != nil {
			return nil, err
		}
		v, err := need(data, name, "token")
		if err != nil {
			return nil, err
		}
		return &authenticator{apply: func(_ context.Context, req *http.Request) error {
			req.Header.Set("Authorization", "Bearer "+v[0])
			return nil
		}}, nil
	case a.OAuth2 != nil:
		name := a.OAuth2.SecretRef.Name
		data, err := r.secret(ctx, ns, name)
		if err != nil {
			return nil, err
		}
		v, err := need(data, name, "clientID", "clientSecret")
		if err != nil {
			return nil, err
		}
		o := a.OAuth2
		return &authenticator{apply: func(ctx context.Context, req *http.Request) error {
			tok, err := r.oauth2Token(ctx, o.TokenURL, v[0], v[1], o.Scopes)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			return nil
		}}, nil
	case a.TLS != nil:
		name := a.TLS.SecretRef.Name
		data, err := r.secret(ctx, ns, name)
		if err != nil {
			return nil, err
		}
		v, err := need(data, name, "tls.crt", "tls.key")
		if err != nil {
			return nil, err
		}
		cert, err := tls.X509KeyPair([]byte(v[0]), []byte(v[1]))
		if err != nil {
			return nil, fmt.Errorf("failed to load client certificate from secret %q: %w", name, err)
		}
		au := &authenticator{tlsCert: &cert}
		if ca := data["ca.crt"]; len(ca) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(ca) {
				return nil, fmt.Errorf("failed to parse ca.crt from secret %q", name)
			}
			au.roots = pool
		}
		return au, nil
	case a.Scm != nil:
		res, err := resolve.Resolve(ctx, r.rt, ps.Namespace, ps.Spec.RepositoryReference.Name)
		if err != nil {
			return nil, err
		}
		h, err := scm.NewHTTPAuth(ctx, r.rt, res)
		if err != nil {
			return nil, err
		}
		return &authenticator{scm: h, apply: h.Apply}, nil
	}
	return &authenticator{}, nil
}

// oauth2Token obtains a client-credentials token (WRCS-64).
func (r *reconciler) oauth2Token(ctx context.Context, tokenURL, id, secret string, scopes []string) (string, error) {
	try := func(inBody bool) (int, string, error) {
		form := url.Values{"grant_type": {"client_credentials"}}
		if len(scopes) > 0 {
			form.Set("scope", strings.Join(scopes, " "))
		}
		if inBody {
			form.Set("client_id", id)
			form.Set("client_secret", secret)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return 0, "", fmt.Errorf("oauth2: %w", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		if !inBody {
			req.SetBasicAuth(url.QueryEscape(id), url.QueryEscape(secret))
		}
		resp, err := r.rt.HTTPClient(30 * time.Second).Do(req)
		if err != nil {
			return 0, "", fmt.Errorf("oauth2: cannot fetch token: %w", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return 0, "", fmt.Errorf("oauth2: cannot fetch token: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			return resp.StatusCode, "", fmt.Errorf("oauth2: cannot fetch token: %s\nResponse: %s", resp.Status, body)
		}
		var tok string
		var j map[string]any
		if json.Unmarshal(body, &j) == nil {
			tok, _ = j["access_token"].(string)
		} else if vals, err := url.ParseQuery(string(body)); err == nil {
			tok = vals.Get("access_token")
		}
		if tok == "" {
			return resp.StatusCode, "", errors.New("oauth2: server response missing access_token")
		}
		return resp.StatusCode, tok, nil
	}
	code, tok, err := try(false)
	if err != nil && (code == http.StatusUnauthorized || code == http.StatusBadRequest) {
		if _, tok2, err2 := try(true); err2 == nil {
			return tok2, nil
		}
	}
	return tok, err
}

// hostCheck implements WRCS-67 for one URL.
func hostCheck(allowed, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", raw, err)
	}
	if u.Host == "" {
		return fmt.Errorf("URL %q has no host", raw)
	}
	ok := false
	if strings.Contains(allowed, ":") && !strings.HasSuffix(allowed, "]") || strings.Contains(allowed, "]:") {
		ok = strings.EqualFold(u.Host, allowed)
	} else {
		ok = strings.EqualFold(u.Hostname(), strings.Trim(allowed, "[]"))
	}
	if !ok {
		return fmt.Errorf("URL host %q is not allowed for the configured SCM provider; permitted host: %q", u.Host, allowed)
	}
	return nil
}

// execute implements WRCS-44.
func (r *reconciler) execute(ctx context.Context, w *v1alpha1.WebRequestCommitStatus, ps *v1alpha1.PromotionStrategy, rq *request) (*response, error) {
	au, err := r.authFor(ctx, w, ps)
	if err != nil {
		return nil, err
	}
	if au.scm != nil {
		if err := hostCheck(au.scm.AllowedHost(), rq.url); err != nil {
			return nil, err
		}
	}
	timeout := 30 * time.Second
	if w.Spec.HTTPRequest.Timeout != "" {
		d, err := core.ParseDuration(w.Spec.HTTPRequest.Timeout)
		if err != nil {
			return nil, err
		}
		if d > 0 {
			timeout = d
		}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var body io.Reader
	if rq.hasBody {
		body = strings.NewReader(rq.body)
	}
	req, err := http.NewRequestWithContext(ctx, rq.method, rq.url, body)
	if err != nil {
		return nil, fmt.Errorf("failed to build request: %w", err)
	}
	for k, v := range rq.headers {
		req.Header.Set(k, v)
	}
	if au.apply != nil {
		if err := au.apply(ctx, req); err != nil {
			return nil, err
		}
	}
	tr := r.rt.HTTPTransport()
	if au.tlsCert != nil {
		cfg := tr.TLSClientConfig.Clone()
		cfg.Certificates = []tls.Certificate{*au.tlsCert}
		if au.roots != nil {
			cfg.RootCAs = au.roots
		}
		tr.TLSClientConfig = cfg
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Transport: tr,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if au.scm != nil {
				prev := via[len(via)-1]
				if prev.URL.Scheme == "https" && next.URL.Scheme != "https" {
					return fmt.Errorf("refusing to follow redirect to %q with SCM credentials: scheme downgrade from https to %s", next.URL.String(), next.URL.Scheme)
				}
				if err := hostCheck(au.scm.AllowedHost(), next.URL.String()); err != nil {
					return fmt.Errorf("refusing to follow redirect to %q with SCM credentials: %w", next.URL.String(), err)
				}
				return au.scm.Apply(next.Context(), next)
			}
			if !strings.EqualFold(next.URL.Host, via[0].URL.Host) {
				next.Header.Del("Authorization")
			} else if au.apply != nil && next.Header.Get("Authorization") == "" {
				_ = au.apply(next.Context(), next)
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}
	out := &response{StatusCode: resp.StatusCode, Headers: map[string][]string{}}
	var parsed any
	if len(raw) > 0 && json.Unmarshal(raw, &parsed) == nil {
		out.Body = parsed
	} else {
		out.Body = string(raw)
	}
	for k, v := range resp.Header {
		out.Headers[http.CanonicalHeaderKey(k)] = append([]string(nil), v...)
	}
	return out, nil
}
