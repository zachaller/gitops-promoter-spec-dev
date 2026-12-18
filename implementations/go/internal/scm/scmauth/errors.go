package scmauth

import (
	"errors"
	"fmt"
)

// Secret-key errors of scm.md SCM-6 (shared by the API clients and git, git.md GIT-7).

// MissingTokenError is SCM-6's GitLab / Bitbucket Cloud text.
func MissingTokenError(secret string) error {
	return fmt.Errorf("secret %q is missing required data key 'token'", secret)
}

// ErrAzureTokenNotFound is SCM-6's Azure DevOps text.
var ErrAzureTokenNotFound = errors.New("azure DevOps token not found in secret")

// GiteaCredentials validates Gitea/Forgejo keys (SCM-6).
func GiteaCredentials(secret, token, user, pass string) error {
	hasBasic := user != "" && pass != ""
	switch {
	case token == "" && !hasBasic:
		return fmt.Errorf("missing token or user/password keys in the secret %q", secret)
	case token != "" && hasBasic:
		return fmt.Errorf("too many authentication methods in the secret %q, choose one between token or user/password", secret)
	}
	return nil
}

// BitbucketDataCenterCredentials validates Bitbucket Data Center keys (SCM-6, GIT-7).
func BitbucketDataCenterCredentials(secret, token, user, pass string) error {
	if token == "" && (user == "" || pass == "") {
		return fmt.Errorf("secret %q must contain either 'token' or both 'username' and 'password'", secret)
	}
	return nil
}
