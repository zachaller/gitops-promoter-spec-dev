// Package resolve finds the GitRepository, its ScmProvider or ClusterScmProvider, and the provider's Secret for
// an object (common.md C-80 to C-84), with the exact error texts of C-82.
package resolve

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// Result is a successful resolution.
type Result struct {
	// Namespace of the object being resolved (and of the GitRepository).
	Namespace     string
	GitRepository *v1alpha1.GitRepository
	// ProviderKind is "ScmProvider" or "ClusterScmProvider".
	ProviderKind string
	ProviderName string
	// ProviderNamespace is the ScmProvider's namespace, "" for a ClusterScmProvider.
	ProviderNamespace string
	// Provider is the provider's spec (exactly one provider block is set).
	Provider *v1alpha1.ScmProviderSpec
	// ProviderObject is the *v1alpha1.ScmProvider or *v1alpha1.ClusterScmProvider.
	ProviderObject core.Object
	// Secret is nil only for an Azure DevOps ClusterScmProvider with workloadIdentity (C-83).
	Secret *corev1.Secret
}

// SecretValue returns Secret.data[key] as a string ("" when missing or no Secret).
func (r *Result) SecretValue(key string) string {
	if r.Secret == nil {
		return ""
	}
	return string(r.Secret.Data[key])
}

// SecretName is the provider's secretRef name ("" when none).
func (r *Result) SecretName() string {
	if r.Provider.SecretRef == nil {
		return ""
	}
	return r.Provider.SecretRef.Name
}

// MissingError is returned (wrapped in the C-82 text) when an object of the chain does not exist (or is hidden).
// PR-14 uses Type and Name.
type MissingError struct {
	// Type is "promoter.argoproj.io/GitRepository", "promoter.argoproj.io/ScmProvider",
	// "promoter.argoproj.io/ClusterScmProvider" or "Secret".
	Type string
	Name string
	msg  string
}

func (e *MissingError) Error() string { return e.msg }

// AsMissing returns the MissingError in err's chain, if any.
func AsMissing(err error) (*MissingError, bool) {
	var m *MissingError
	if errors.As(err, &m) {
		return m, true
	}
	return nil, false
}

func wrap(typ, name, prefix string, err error) error {
	msg := prefix + err.Error()
	if apierrors.IsNotFound(err) {
		return &MissingError{Type: typ, Name: name, msg: msg}
	}
	return errors.New(msg)
}

// Resolve resolves the GitRepository gitRepoName in namespace ns (C-80 to C-83). Errors are exactly the C-82
// descriptions (callers add the prefix their spec gives).
func Resolve(ctx context.Context, rt *core.Runtime, ns, gitRepoName string) (*Result, error) {
	repo := &v1alpha1.GitRepository{}
	if err := rt.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: gitRepoName}, repo); err != nil {
		return nil, wrap("promoter.argoproj.io/GitRepository", gitRepoName, "failed to get GitRepository: ", err)
	}
	return ResolveRepository(ctx, rt, repo)
}

// ResolveRepository is Resolve for an already read GitRepository.
func ResolveRepository(ctx context.Context, rt *core.Runtime, repo *v1alpha1.GitRepository) (*Result, error) {
	res := &Result{Namespace: repo.Namespace, GitRepository: repo}
	ref := repo.Spec.ScmProviderRef
	kind := ref.Kind
	if kind == "" {
		kind = v1alpha1.ScmProviderKind
	}
	switch kind {
	case v1alpha1.ScmProviderKind:
		p := &v1alpha1.ScmProvider{}
		if err := rt.Client.Get(ctx, types.NamespacedName{Namespace: repo.Namespace, Name: ref.Name}, p); err != nil {
			return nil, wrap("promoter.argoproj.io/ScmProvider", ref.Name, "failed to get ScmProvider: ", err)
		}
		res.ProviderKind, res.ProviderName, res.ProviderNamespace = kind, p.Name, p.Namespace
		res.Provider, res.ProviderObject = &p.Spec, p
	case v1alpha1.ClusterScmProviderKind:
		enabled, err := rt.ClusterScmProviderEnabled(ctx)
		if err != nil {
			return nil, err
		}
		if !enabled {
			return nil, fmt.Errorf("GitRepository %s references ClusterScmProvider %s, but ClusterScmProvider support is disabled (ControllerConfiguration spec.clusterScmProvider.mode)",
				core.Quote(repo.Name), core.Quote(ref.Name))
		}
		p := &v1alpha1.ClusterScmProvider{}
		if err := rt.Client.Get(ctx, types.NamespacedName{Name: ref.Name}, p); err != nil {
			return nil, wrap("promoter.argoproj.io/ClusterScmProvider", ref.Name, "failed to get ClusterScmProvider: ", err)
		}
		res.ProviderKind, res.ProviderName = kind, p.Name
		res.Provider, res.ProviderObject = &p.Spec, p
	default:
		return nil, fmt.Errorf("unsupported ScmProvider kind: %s", kind)
	}

	if res.Provider.ProviderName() != repo.Spec.ProviderName() {
		return nil, errors.New("wrong ScmProvider configured for Repository")
	}

	if kind == v1alpha1.ClusterScmProviderKind && res.Provider.AzureDevOps != nil && res.Provider.AzureDevOps.WorkloadIdentity != nil {
		return res, nil // C-83: no Secret
	}
	if res.Provider.SecretRef == nil || res.Provider.SecretRef.Name == "" {
		return nil, fmt.Errorf("%s %s has no secretRef", kind, core.Quote(res.ProviderName))
	}
	secretNS := repo.Namespace
	if kind == v1alpha1.ClusterScmProviderKind {
		secretNS = rt.Namespace
	}
	secret, err := rt.GetSecret(ctx, secretNS, res.Provider.SecretRef.Name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil, &MissingError{Type: "Secret", Name: res.Provider.SecretRef.Name,
				msg: fmt.Sprintf("secret from %s not found: %s", kind, err.Error())}
		}
		return nil, fmt.Errorf("failed to get Secret from %s: %w", kind, err)
	}
	res.Secret = secret
	return res, nil
}
