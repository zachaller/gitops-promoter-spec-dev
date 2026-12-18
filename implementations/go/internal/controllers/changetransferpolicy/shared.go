package changetransferpolicy

import (
	"context"
	"fmt"
	"path"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/git"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/resolve"
)

// OpenRepo resolves the GitRepository repoName in ns and opens a local copy for identity, with the error texts of
// change-transfer-policy.md CTP-12 (also used by CTPH-4 and RAC-8). cloneSuffix is appended to the clone error
// prefix (RAC-30 uses " for unblock").
func OpenRepo(ctx context.Context, rt *core.Runtime, ns, repoName, identity, cloneSuffix string) (*git.Repo, *resolve.Result, error) {
	res, err := resolve.Resolve(ctx, rt, ns, repoName)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get ScmProvider and secret for repo %s: %w", core.Quote(repoName), err)
	}
	acc, err := git.AccessFor(ctx, rt, res)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create git auth provider for ScmProvider %s: %w", core.Quote(res.ProviderName), err)
	}
	repo, err := git.For(rt).Open(ctx, acc, identity)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to clone repo %s%s: %w", core.Quote(repoName), cloneSuffix, err)
	}
	return repo, res, nil
}

// promoterTrailerPrefixes are the line prefixes CTP-21 removes from status.active.hydrated.body.
var promoterTrailerPrefixes = []string{
	"Pull-request-id", "Pull-request-source-branch", "Pull-request-target-branch", "Pull-request-creation-time",
	"Pull-request-merge-time", "Pull-request-url", "Commit-status-active-", "Commit-status-proposed-",
	"Sha-hydrated-active", "Sha-hydrated-proposed", "Sha-dry-active", "Sha-dry-proposed",
	"Promoter-merge-commit-snapshot-mismatch", "Promoter-restored-from", "Promoter-restore-unblocked-at",
}

// StripPromoterTrailers removes the promoter's own trailer lines from a commit body (CTP-21, CTPH-14).
func StripPromoterTrailers(body string) string {
	lines := strings.Split(body, "\n")
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		drop := false
		for _, p := range promoterTrailerPrefixes {
			if strings.HasPrefix(l, p) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, l)
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// MetadataPath is the metadata path of an active path (Terms).
func MetadataPath(activePath string) string {
	if activePath == "" {
		return "hydrator.metadata"
	}
	return path.Join(activePath, "hydrator.metadata")
}

// GetFresh reads obj directly from the API server (not the informer cache, which may lag behind this process's
// own last status write and so make an evaluation compare against an outdated stored status). Objects hidden by
// rules C-14, C-21 and C-22 read as NotFound.
func GetFresh(ctx context.Context, rt *core.Runtime, key types.NamespacedName, obj client.Object) error {
	if err := rt.API.Get(ctx, key, obj); err != nil {
		return err
	}
	if !rt.Visible(obj) {
		return apierrors.NewNotFound(schema.GroupResource{Group: "promoter.argoproj.io"}, key.Name)
	}
	return nil
}
