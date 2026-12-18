// Package git implements every git operation of git.md (module M1).
//
// FROZEN PUBLIC API: other modules (M2, M3, M4) call the exported identifiers in this file. M1 fills in the
// bodies (and may add unexported files) but must not change these signatures without telling the lead.
// Error texts that git.md fixes (GIT-13, GIT-14, GIT-55, GIT-62, GIT-70) are produced here; feature-level
// wrapping (for example `failed to get SHA for active branch "<A>": <cause>`) is done by the callers.
package git

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
)

// ErrNotImplemented is returned by stubs that M1 has not written yet.
var ErrNotImplemented = errors.New("git: not implemented")

// Trailer keys (GIT-38).
const (
	TrailerShaDryActive            = "Sha-dry-active"
	TrailerShaDryProposed          = "Sha-dry-proposed"
	TrailerShaHydratedActive       = "Sha-hydrated-active"
	TrailerShaHydratedProposed     = "Sha-hydrated-proposed"
	TrailerPullRequestID           = "Pull-request-id"
	TrailerPullRequestURL          = "Pull-request-url"
	TrailerPullRequestSourceBranch = "Pull-request-source-branch"
	TrailerPullRequestTargetBranch = "Pull-request-target-branch"
	TrailerPullRequestCreationTime = "Pull-request-creation-time"
	TrailerPullRequestMergeTime    = "Pull-request-merge-time"
	TrailerSnapshotMismatch        = "Promoter-merge-commit-snapshot-mismatch"
	TrailerRestoredFrom            = "Promoter-restored-from"
	TrailerRestoreUnblockedAt      = "Promoter-restore-unblocked-at"
)

// ---- pure helpers (no git process needed) --------------------------------------------------------------------

// Trailer is one `Key: value` trailer line.
type Trailer struct{ Key, Value string }

// ParseTrailers returns the trailers of message (GIT-35: as `git interpret-trailers --only-trailers`).
func ParseTrailers(message string) []Trailer { return parseTrailers(message) }

// TrailerMap groups trailers by key, values in order (the shape of a history note, GIT-50).
func TrailerMap(ts []Trailer) map[string][]string {
	m := map[string][]string{}
	for _, t := range ts {
		m[t.Key] = append(m[t.Key], t.Value)
	}
	return m
}

// First returns the first value of key in m, or "".
func First(m map[string][]string, key string) string {
	if v := m[key]; len(v) > 0 {
		return v[0]
	}
	return ""
}

// AddTrailer returns message with trailer `key: value` added (GIT-37).
func AddTrailer(message, key, value string) string { return addTrailer(message, key, value) }

// EncodeHistoryNote encodes a history note (GIT-50: compact JSON, sorted keys, trailing newline).
func EncodeHistoryNote(m map[string][]string) string { return encodeHistoryNote(m) }

// ---- access (GIT-1, GIT-5, GIT-6, GIT-7) ---------------------------------------------------------------------

// Access is everything needed to reach one repository over HTTPS.
type Access struct {
	// URL is the HTTPS clone URL (GIT-1).
	URL string
	// WebURL is URL without the trailing `.git` (GIT-31); used as `repoURL` in metadata.
	WebURL string
	// Username/Password are the HTTP Basic credentials (GIT-5).
	Username, Password string
	// ExtraHeader is an extra `Name: value` header sent on requests under ExtraHeaderURLPrefix (GIT-6); "" if none.
	ExtraHeader, ExtraHeaderURLPrefix string
	// Err, when set, makes every git request fail with it (GIT-7).
	Err error
}

// AccessFor builds the Access for a resolved GitRepository (common.md C-80..C-84 resolution result).
// Fails with the credential errors of scm.md SCM-6 / git.md GIT-5..GIT-7.
func AccessFor(ctx context.Context, rt *core.Runtime, res *resolve.Result) (*Access, error) {
	return accessFor(ctx, rt, res)
}

// ---- local copies (GIT-10) -----------------------------------------------------------------------------------

// Manager owns all local copies of the process. Get it with For(rt).
type Manager struct {
	rt *core.Runtime
}

var (
	mgrOnce sync.Once
	mgr     *Manager
)

// For returns the process-wide Manager.
func For(rt *core.Runtime) *Manager {
	mgrOnce.Do(func() { mgr = &Manager{rt: rt} })
	return mgr
}

// Open returns a handle on a local copy of the repository for identity (any string unique per writer, e.g.
// "ctp/<namespace>/<name>"). Handles with the same identity are serialised: Open blocks until the previous
// handle of that identity is closed. Always Close the handle.
func (m *Manager) Open(ctx context.Context, acc *Access, identity string) (*Repo, error) {
	return m.open(ctx, acc, identity)
}

// Repo is an open local copy. Methods read the server's current state as git.md requires.
type Repo struct {
	acc     *Access
	dir     string
	env     []string
	release func()
	state   *localState
}

// Close releases the handle.
func (r *Repo) Close() { r.close() }

// Commit is one commit of a log.
type Commit struct {
	SHA           string
	Parents       []string
	Message       string // full message
	AuthorName    string
	CommitterTime time.Time
}

// BranchTip returns the tip of branch on the server, fetching it (GIT-12). A missing branch fails with a text
// containing `couldn't find remote ref refs/heads/<B>` (GIT-14).
func (r *Repo) BranchTip(ctx context.Context, branch string) (string, error) {
	return r.branchTip(ctx, branch)
}

// BranchTips reads several tips at once with ls-remote, without fetching (GIT-13 error text on missing branches).
func (r *Repo) BranchTips(ctx context.Context, branches []string) (map[string]string, error) {
	return r.branchTips(ctx, branches)
}

// FetchNotes fetches refs/notes/hydrator.metadata and refs/notes/promoter.history from the server (GIT-41,
// GIT-43). It returns the server SHA of refs/notes/promoter.history ("" if absent) for CTPH-6.
func (r *Repo) FetchNotes(ctx context.Context) (historyRef string, err error) {
	return r.fetchNotes(ctx)
}

// CommitMetadata reads GIT-30 metadata of sha (sha, commitTime, author, subject, body). repoURL is NOT set
// (change-transfer-policy.md CTP-21: hydrated objects never carry repoURL); use Access.WebURL where GIT-31 asks.
func (r *Repo) CommitMetadata(ctx context.Context, sha string) (*v1alpha1.CommitShaState, error) {
	return r.commitMetadata(ctx, sha)
}

// DryMetadata reads the dry metadata of hydrated commit sha (GIT-20..GIT-23) with the active path ("" = root).
// found=false when the file is absent (not an error).
func (r *Repo) DryMetadata(ctx context.Context, sha, activePath string) (meta *v1alpha1.CommitShaState, found bool, err error) {
	return r.dryMetadata(ctx, sha, activePath)
}

// HydratorNote returns the hydrator note for branch tip (GIT-42) given the expected dry SHA. Call FetchNotes
// first in the same evaluation. nil = no result.
func (r *Repo) HydratorNote(ctx context.Context, tip, expectedDrySha string) (*v1alpha1.HydratorMetadata, error) {
	return r.hydratorNote(ctx, tip, expectedDrySha)
}

// History returns the promotion-history note of sha (GIT-51); present=false when absent.
func (r *Repo) History(ctx context.Context, sha string) (m map[string][]string, present bool, err error) {
	return r.history(ctx, sha)
}

// HistoryOrTrailers returns History(sha) if present, else the trailers of sha's message (GIT-51, GIT-36).
func (r *Repo) HistoryOrTrailers(ctx context.Context, sha string) (map[string][]string, error) {
	return r.historyOrTrailers(ctx, sha)
}

// FirstParentLog lists the first-parent chain starting at rev (a SHA or "origin/<branch>"-style ref resolved by
// M1; pass a SHA returned by BranchTip), newest first, at most max commits.
func (r *Repo) FirstParentLog(ctx context.Context, sha string, max int) ([]Commit, error) {
	return r.firstParentLog(ctx, sha, max)
}

// IsAncestor reports whether ancestor is an ancestor of (or equal to) descendant. ErrUnknownCommit when either
// commit is not known locally after fetching.
func (r *Repo) IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	return r.isAncestor(ctx, ancestor, descendant)
}

// ErrUnknownCommit is returned (wrapped) when a commit is not known.
var ErrUnknownCommit = errors.New("unknown commit")

// HasConflict implements GIT-55 for the current tips of active and proposed branches.
func (r *Repo) HasConflict(ctx context.Context, activeBranch, proposedBranch string) (bool, error) {
	return r.hasConflict(ctx, activeBranch, proposedBranch)
}

// ResolveConflict writes and pushes the merge commit of GIT-60 (activePath "") or GIT-61 onto proposedBranch.
func (r *Repo) ResolveConflict(ctx context.Context, activeBranch, proposedBranch, activePath string) error {
	return r.resolveConflict(ctx, activeBranch, proposedBranch, activePath)
}

// WriteNoteResult reports what WriteHistoryNote did.
type WriteNoteResult struct {
	Written  bool
	Mismatch bool   // step 4 of GIT-52 applied (Promoter-merge-commit-snapshot-mismatch)
	OldDry   string // first Sha-dry-proposed of the message (when Mismatch)
	NewDry   string // drySha of the merge commit's metadata file (when Mismatch)
}

// WriteHistoryNote implements GIT-52/GIT-53 for merge commit mergeSha and requested PR message.
func (r *Repo) WriteHistoryNote(ctx context.Context, mergeSha, message, activePath string) (WriteNoteResult, error) {
	return r.writeHistoryNote(ctx, mergeSha, message, activePath)
}

// RestoreResult is the result of Restore (GIT-70).
type RestoreResult struct {
	ActiveSha     string
	BlockedDrySha string
	Unchanged     bool // step 4 "unchanged" case (nothing written, not a repeat)
	Repeat        bool // step 4 repeat case
}

// Restore implements GIT-70 on activeBranch with optional activePath and target commit.
func (r *Repo) Restore(ctx context.Context, activeBranch, activePath, target string) (RestoreResult, error) {
	return r.restore(ctx, activeBranch, activePath, target)
}

// RestoreState is GIT-71's restore block state.
type RestoreState struct {
	IsRestore     bool
	RestoredFrom  string
	Unblocked     bool
	BlockedDrySha string
}

// GetRestoreState implements GIT-71 for sha with activePath.
func (r *Repo) GetRestoreState(ctx context.Context, sha, activePath string) (RestoreState, error) {
	return r.getRestoreState(ctx, sha, activePath)
}

// Unblock implements GIT-75. done=false means "not a restore".
func (r *Repo) Unblock(ctx context.Context, sha string, t time.Time) (done bool, err error) {
	return r.unblock(ctx, sha, t)
}
