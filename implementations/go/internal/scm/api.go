// Package scm is the SCM abstraction of scm.md with all providers of scm-*.md (module M1).
//
// FROZEN PUBLIC API: M2, M3 and M4 call the exported identifiers in this file. M1 implements them (one
// unexported file per provider: github.go, gitlab.go, gitea.go (Gitea + Forgejo), bitbucketcloud.go,
// bitbucketdc.go, azuredevops.go, fake.go) and may add unexported helpers, but must not change these
// signatures without telling the lead.
package scm

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
)

// ErrNotImplemented is returned by stubs that M1 has not written yet.
var ErrNotImplemented = errors.New("scm: not implemented")

// PR states (SCM-31).
const (
	StateOpen   = "open"
	StateClosed = "closed"
	StateMerged = "merged"
)

// OpenPullRequest is the result of FindOpenPullRequest (SCM-20..SCM-23).
type OpenPullRequest struct {
	ID        string
	CreatedAt time.Time
	// Labels is meaningful only when LabelsReported (SCM-22).
	Labels         []string
	LabelsReported bool
}

// PullRequestState is the result of GetPullRequest (SCM-30..SCM-33).
type PullRequestState struct {
	State           string // StateOpen, StateClosed, StateMerged
	MergedTargetSHA string // may be ""
	MergedAt        *time.Time
}

// CommitStatusInput is the input of SetCommitStatus (SCM-80).
type CommitStatusInput struct {
	SHA, Name, Description, Phase, URL string
	// Current status.id / status.sha / status.phase of the CommitStatus.
	PrevID, PrevSHA, PrevPhase string
}

// CommitStatusResult holds the new status.id/sha/phase (SCM-82). ID "" means "leave status.id unchanged".
type CommitStatusResult struct {
	ID, SHA, Phase string
}

// Provider is one SCM client bound to one repository (SCM-10). All methods are safe for concurrent use.
type Provider interface {
	// FindOpenPullRequest returns nil, nil when not found.
	FindOpenPullRequest(ctx context.Context, sourceBranch, targetBranch string) (*OpenPullRequest, error)
	// GetPullRequest returns nil, nil when the SCM answers 404 (SCM-30).
	GetPullRequest(ctx context.Context, id string) (*PullRequestState, error)
	CreatePullRequest(ctx context.Context, title, head, base, description string) (id string, err error)
	UpdatePullRequest(ctx context.Context, id, title, description string) error
	// MergePullRequest returns the merged target SHA if the SCM reports it (SCM-53), else "".
	MergePullRequest(ctx context.Context, id, message, expectedHeadSHA string) (mergedSHA string, err error)
	ClosePullRequest(ctx context.Context, id string) error
	AddLabels(ctx context.Context, id string, labels []string) error
	RemoveLabels(ctx context.Context, id string, labels []string) error
	// PullRequestURL builds the web URL without an HTTP request (SCM-70).
	PullRequestURL(id string) string
	SetCommitStatus(ctx context.Context, in CommitStatusInput) (CommitStatusResult, error)
}

// NewProvider builds the client for a resolved GitRepository (SCM-1..SCM-6). Errors use the texts of SCM-6 and
// `unsupported SCM provider: <name>`.
func NewProvider(ctx context.Context, rt *core.Runtime, res *resolve.Result) (Provider, error) {
	return newProvider(ctx, rt, res)
}

// HTTPAuth applies a provider's API credentials to arbitrary HTTP requests (web-request-commit-status.md
// WRCS-66/67: `authentication.scm`).
type HTTPAuth interface {
	// AllowedHost is WRCS-67's allowed host (with port if the domain has one).
	AllowedHost() string
	// Apply sets the credentials on req (headers), possibly fetching a token first.
	Apply(ctx context.Context, req *http.Request) error
}

// NewHTTPAuth builds the HTTPAuth for the resolved GitRepository of the PromotionStrategy (WRCS-66; GitHub needs
// the repository owner for its installation token).
func NewHTTPAuth(ctx context.Context, rt *core.Runtime, res *resolve.Result) (HTTPAuth, error) {
	return newHTTPAuth(ctx, rt, res)
}
