// Package scmauth holds credential logic shared by the SCM API clients (internal/scm) and git (internal/git):
// GitHub App installation tokens (scm-github.md GH-5 to GH-8) and Azure DevOps workload identity tokens
// (scm-azuredevops.md AZ-2).
package scmauth

import (
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// GitHubAPIBase returns the API base of GH-1.
func GitHubAPIBase(domain string) string {
	if domain == "" {
		return "https://api.github.com"
	}
	return "https://" + domain + "/api/v3"
}

// GitHubApp identifies one GitHub App configuration.
type GitHubApp struct {
	Domain         string
	AppID          int64
	InstallationID int64
	PrivateKeyPEM  []byte
	SecretName     string
}

type instKey struct {
	domain string
	appID  int64
	owner  string
}

type instEntry struct {
	id      int64
	err     error
	expires time.Time
}

type tokenKey struct {
	base  string
	appID int64
	inst  int64
	key   string
}

type tokenEntry struct {
	token   string
	expires time.Time
}

var (
	cacheMu   sync.Mutex
	instCache = map[instKey]instEntry{}
	tokCache  = map[tokenKey]tokenEntry{}
	keyCache  = map[string]*rsa.PrivateKey{}
)

func (a *GitHubApp) parseKey() (*rsa.PrivateKey, string, error) {
	if len(a.PrivateKeyPEM) == 0 {
		return nil, "", fmt.Errorf("secret %q is missing required data key 'githubAppPrivateKey' for GitHub App %d", a.SecretName, a.AppID)
	}
	sum := sha256.Sum256(a.PrivateKeyPEM)
	h := hex.EncodeToString(sum[:])
	cacheMu.Lock()
	k := keyCache[h]
	cacheMu.Unlock()
	if k != nil {
		return k, h, nil
	}
	block, _ := pem.Decode(a.PrivateKeyPEM)
	if block == nil {
		return nil, "", fmt.Errorf("failed to parse private key of GitHub App %d: no PEM block found in 'githubAppPrivateKey'", a.AppID)
	}
	var key *rsa.PrivateKey
	if k1, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k1
	} else if k8, err8 := x509.ParsePKCS8PrivateKey(block.Bytes); err8 == nil {
		rk, ok := k8.(*rsa.PrivateKey)
		if !ok {
			return nil, "", fmt.Errorf("failed to parse private key of GitHub App %d: not an RSA key", a.AppID)
		}
		key = rk
	} else {
		return nil, "", fmt.Errorf("failed to parse private key of GitHub App %d: %v", a.AppID, err)
	}
	cacheMu.Lock()
	keyCache[h] = key
	cacheMu.Unlock()
	return key, h, nil
}

// JWT returns a fresh App JWT (GH-5).
func (a *GitHubApp) JWT() (string, error) {
	key, _, err := a.parseKey()
	if err != nil {
		return "", err
	}
	now := time.Now()
	iat := now.Add(-30 * time.Second)
	claims := jwt.RegisteredClaims{
		Issuer:    strconv.FormatInt(a.AppID, 10),
		IssuedAt:  jwt.NewNumericDate(iat),
		ExpiresAt: jwt.NewNumericDate(iat.Add(2 * time.Minute)),
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(key)
	if err != nil {
		return "", fmt.Errorf("failed to sign JWT of GitHub App %d: %w", a.AppID, err)
	}
	return s, nil
}

func ghRequest(ctx context.Context, hc *http.Client, method, u, auth string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github.v3+json")
	req.Header.Set("Authorization", auth)
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

func ghErr(method, u string, code int, body []byte) error {
	msg := strings.TrimSpace(string(body))
	var m struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &m) == nil && m.Message != "" {
		msg = m.Message
	}
	return fmt.Errorf("%s %s: %d %s", method, u, code, msg)
}

// InstallationID returns the installation ID for owner (GH-6).
func (a *GitHubApp) InstallationIDFor(ctx context.Context, hc *http.Client, owner string) (int64, error) {
	if a.InstallationID != 0 {
		return a.InstallationID, nil
	}
	k := instKey{domain: a.Domain, appID: a.AppID, owner: strings.ToLower(owner)}
	cacheMu.Lock()
	e, ok := instCache[k]
	cacheMu.Unlock()
	if ok && time.Now().Before(e.expires) {
		return e.id, e.err
	}
	jwtStr, err := a.JWT()
	if err != nil {
		return 0, err
	}
	base := GitHubAPIBase(a.Domain)
	for _, kind := range []string{"orgs", "users"} {
		u := base + "/" + kind + "/" + url.PathEscape(owner) + "/installation"
		code, body, err := ghRequest(ctx, hc, http.MethodGet, u, "Bearer "+jwtStr)
		if err != nil {
			return 0, fmt.Errorf("GET %s: %w", u, err)
		}
		if code == http.StatusOK {
			var r struct {
				ID int64 `json:"id"`
			}
			if err := json.Unmarshal(body, &r); err != nil || r.ID == 0 {
				return 0, fmt.Errorf("GET %s: invalid installation response for GitHub App %d", u, a.AppID)
			}
			cacheMu.Lock()
			instCache[k] = instEntry{id: r.ID, expires: time.Now().Add(30 * time.Minute)}
			cacheMu.Unlock()
			return r.ID, nil
		}
		if code != http.StatusNotFound {
			return 0, ghErr(http.MethodGet, u, code, body)
		}
	}
	nf := fmt.Errorf("installation of app %d not found for org: %s", a.AppID, owner)
	cacheMu.Lock()
	instCache[k] = instEntry{err: nf, expires: time.Now().Add(time.Minute)}
	cacheMu.Unlock()
	return 0, nf
}

// Token returns an installation token for owner's installation (GH-6, GH-7), refreshed before it expires.
func (a *GitHubApp) Token(ctx context.Context, hc *http.Client, owner string) (string, error) {
	_, keyHash, err := a.parseKey()
	if err != nil {
		return "", err
	}
	inst, err := a.InstallationIDFor(ctx, hc, owner)
	if err != nil {
		return "", err
	}
	base := GitHubAPIBase(a.Domain)
	k := tokenKey{base: base, appID: a.AppID, inst: inst, key: keyHash}
	cacheMu.Lock()
	e, ok := tokCache[k]
	cacheMu.Unlock()
	if ok && time.Until(e.expires) > time.Minute {
		return e.token, nil
	}
	jwtStr, err := a.JWT()
	if err != nil {
		return "", err
	}
	u := fmt.Sprintf("%s/app/installations/%d/access_tokens", base, inst)
	code, body, err := ghRequest(ctx, hc, http.MethodPost, u, "Bearer "+jwtStr)
	if err != nil {
		return "", fmt.Errorf("POST %s: %w", u, err)
	}
	if code != http.StatusCreated && code != http.StatusOK {
		if code == http.StatusNotFound {
			// The installation may be gone: forget the cached lookup.
			cacheMu.Lock()
			delete(instCache, instKey{domain: a.Domain, appID: a.AppID, owner: strings.ToLower(owner)})
			cacheMu.Unlock()
		}
		return "", ghErr(http.MethodPost, u, code, body)
	}
	var r struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.Token == "" {
		return "", fmt.Errorf("POST %s: invalid access token response for GitHub App %d", u, a.AppID)
	}
	if r.ExpiresAt.IsZero() {
		r.ExpiresAt = time.Now().Add(time.Hour)
	}
	cacheMu.Lock()
	tokCache[k] = tokenEntry{token: r.Token, expires: r.ExpiresAt}
	cacheMu.Unlock()
	return r.Token, nil
}

// ErrNoToken is returned when a token source has no credentials.
var ErrNoToken = errors.New("no token")
