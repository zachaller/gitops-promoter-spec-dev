package scmauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// AzureDevOpsScope is the Entra ID scope of Azure DevOps (AZ-2).
const AzureDevOpsScope = "499b84ac-1321-427f-aa17-267ca6975798/.default"

type azKey struct{ tenant, client string }

type azEntry struct {
	token   string
	expires time.Time
}

var (
	azMu    sync.Mutex
	azCache = map[azKey]azEntry{}
)

// AzureWorkloadToken obtains an Entra ID access token for Azure DevOps with the federated token of the process
// environment (AZURE_CLIENT_ID, AZURE_TENANT_ID, AZURE_FEDERATED_TOKEN_FILE, AZURE_AUTHORITY_HOST), with
// clientID/tenantID overriding the environment when non-empty.
func AzureWorkloadToken(ctx context.Context, hc *http.Client, clientID, tenantID string) (string, error) {
	if clientID == "" {
		clientID = os.Getenv("AZURE_CLIENT_ID")
	}
	if tenantID == "" {
		tenantID = os.Getenv("AZURE_TENANT_ID")
	}
	file := os.Getenv("AZURE_FEDERATED_TOKEN_FILE")
	if clientID == "" || tenantID == "" || file == "" {
		return "", fmt.Errorf("failed to get Azure workload identity token: AZURE_CLIENT_ID, AZURE_TENANT_ID and AZURE_FEDERATED_TOKEN_FILE must be set (client ID %q, tenant ID %q)", clientID, tenantID)
	}
	k := azKey{tenant: tenantID, client: clientID}
	azMu.Lock()
	e, ok := azCache[k]
	azMu.Unlock()
	if ok && time.Until(e.expires) > 5*time.Minute {
		return e.token, nil
	}
	assertion, err := os.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("failed to read federated token file: %w", err)
	}
	authority := os.Getenv("AZURE_AUTHORITY_HOST")
	if authority == "" {
		authority = "https://login.microsoftonline.com/"
	}
	if !strings.HasSuffix(authority, "/") {
		authority += "/"
	}
	u := authority + url.PathEscape(tenantID) + "/oauth2/v2.0/token"
	form := url.Values{
		"grant_type":            {"client_credentials"},
		"client_id":             {clientID},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
		"client_assertion":      {strings.TrimSpace(string(assertion))},
		"scope":                 {AzureDevOpsScope},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to get Azure workload identity token: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to get Azure workload identity token: POST %s: %s: %s", u, resp.Status, strings.TrimSpace(string(body)))
	}
	var r struct {
		AccessToken string      `json:"access_token"`
		ExpiresIn   json.Number `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &r); err != nil || r.AccessToken == "" {
		return "", fmt.Errorf("failed to get Azure workload identity token: invalid token response")
	}
	secs, _ := r.ExpiresIn.Int64()
	if secs <= 0 {
		secs = 3600
	}
	azMu.Lock()
	azCache[k] = azEntry{token: r.AccessToken, expires: time.Now().Add(time.Duration(secs) * time.Second)}
	azMu.Unlock()
	return r.AccessToken, nil
}
