package changetransferpolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/exprlang"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/tmpl"
)

// ---- CTP-40 --------------------------------------------------------------------------------------------------

func (e *evaluation) resolveConflicts(ctx context.Context) (bool, error) {
	c := e.c
	P, A := c.Spec.ProposedBranch, c.Spec.ActiveBranch
	if c.Status.Proposed.Hydrated.Sha == c.Status.Active.Hydrated.Sha {
		return false, nil
	}
	conflict, err := e.repo.HasConflict(ctx, A, P)
	if err != nil {
		return false, fmt.Errorf("failed to git merge for conflict resolution: failed to check for conflicts between branches %s and %s: %w",
			core.Quote(P), core.Quote(A), err)
	}
	if !conflict {
		return false, nil
	}
	if err := e.repo.ResolveConflict(ctx, A, P, c.Spec.ActivePath); err != nil {
		return false, fmt.Errorf("failed to git merge for conflict resolution: failed to merge branches %s and %s with 'ours' strategy: %w",
			core.Quote(P), core.Quote(A), err)
	}
	e.r.rt.Events.Event(c, "Normal", "ResolvedConflict", "ResolvingConflict",
		fmt.Sprintf("Merged %s into %s with 'ours' strategy to resolve conflicts", A, P))
	return true, nil
}

// ---- CTP-45 to CTP-52 ----------------------------------------------------------------------------------------

func (e *evaluation) setPromotionState(ctx context.Context) error {
	rt := e.r.rt
	c := e.c
	st := &c.Status
	T := st.Active.Hydrated.Sha

	// CTP-45
	if st.Proposed.Dry.Sha == st.Active.Dry.Sha {
		if st.PullRequest != nil && st.PullRequest.ID != "" && st.PullRequest.State == v1alpha1.PullRequestOpen {
			prs, err := e.r.listPRs(ctx, c)
			if err != nil {
				return err
			}
			for _, pr := range prs {
				if pr.DeletionTimestamp == nil {
					rt.Trigger(core.KindPullRequest).Enqueue(pr.Namespace, pr.Name)
				}
			}
		}
		return nil
	}

	// CTP-46
	if e.restorePending {
		return nil
	}
	if T != "" && e.restore.IsRestore {
		if !e.restore.Unblocked && e.restore.BlockedDrySha != "" && e.restore.BlockedDrySha == st.Proposed.Dry.Sha {
			return nil
		}
		ok, err := e.repo.IsAncestor(ctx, st.Proposed.Hydrated.Sha, T)
		if err != nil {
			return fmt.Errorf("failed to check whether proposed commit is contained in active branch %s: %w", core.Quote(c.Spec.ActiveBranch), err)
		}
		if ok {
			return nil
		}
	}

	// CTP-47
	name, err := e.prName(ctx)
	if err != nil {
		return err
	}
	existing, err := e.r.readPRFresh(ctx, c.Namespace, name)
	if err != nil {
		return fmt.Errorf("failed to get PullRequest %s: %w", core.Quote(name), err)
	}

	// CTP-48
	if existing != nil {
		switch existing.Status.State {
		case v1alpha1.PullRequestMerged, v1alpha1.PullRequestClosed, v1alpha1.PullRequestMergedOrClosed:
			e.child1 = existing
			return nil
		}
		if existing.DeletionTimestamp != nil {
			e.child1 = existing
			return nil
		}
	}

	// CTP-51, CTP-T1, CTP-L1
	ps, err := e.owningPS(ctx)
	if err != nil {
		return fmt.Errorf("failed to get PromotionStrategy for template: %w", err)
	}
	cc, err := rt.LiveConfig(ctx)
	if err != nil {
		return err
	}
	data := map[string]any{"ChangeTransferPolicy": c, "PromotionStrategy": ps}
	tpl := cc.Spec.PullRequest.Template
	title, err := tmpl.Render(tpl.Title, data)
	if err != nil {
		return fmt.Errorf("failed to template pull request: failed to render pull request title template: %w", err)
	}
	description, err := tmpl.Render(tpl.Description, data)
	if err != nil {
		return fmt.Errorf("failed to template pull request: failed to render pull request description template: %w", err)
	}
	base, err := tmpl.Render(tpl.CommitMessage, data)
	if err != nil {
		return fmt.Errorf("failed to template pull request commit message: failed to render pull request commit message template: %w", err)
	}
	base = strings.TrimRight(base, "\n")

	var labels []string
	if c.Spec.PullRequest != nil && c.Spec.PullRequest.Labels != nil && c.Spec.PullRequest.Labels.Expression != "" {
		labels, err = evaluateLabels(c, ps)
		if err != nil {
			return fmt.Errorf("failed to evaluate pull request labels: failed to evaluate pull request labels expression: %w", err)
		}
	} else if existing != nil {
		labels = existing.Spec.Labels
	}

	// CTP-49
	message := base
	if existing != nil {
		if message == "" {
			message = "Promote to `" + c.Spec.ActiveBranch + "`"
		}
		message += "\n\n" + e.trailerBlock(existing)
	}

	// CTP-50
	state := v1alpha1.PullRequestOpen
	if existing != nil && existing.Spec.State != "" {
		state = existing.Spec.State
	}
	fields := prFields{
		Labels:      prLabels(c),
		Finalizer:   true,
		RepoName:    c.Spec.RepositoryReference.Name,
		Title:       title,
		Description: description,
		Source:      c.Spec.ProposedBranch,
		Target:      c.Spec.ActiveBranch,
		Message:     message,
		MergeSha:    st.Proposed.Hydrated.Sha,
		State:       state,
		SpecLabels:  labels,
	}
	out, err := e.applyPR(ctx, name, fields)
	if err != nil {
		return fmt.Errorf("failed to apply PullRequest %s: %w", core.Quote(name), err)
	}
	e.child1 = out
	e.applied = out
	if existing == nil {
		rt.Events.Event(c, "Normal", "PullRequestCreated", "CreatingPullRequest", "Pull Request "+name+" created")
	}
	return nil
}

// prName implements CTP-47.
func (e *evaluation) prName(ctx context.Context) (string, error) {
	c := e.c
	repo := &v1alpha1.GitRepository{}
	if err := e.r.rt.Client.Get(ctx, types.NamespacedName{Namespace: c.Namespace, Name: c.Spec.RepositoryReference.Name}, repo); err != nil {
		return "", fmt.Errorf("failed to get GitRepository %s: %w", core.Quote(c.Spec.RepositoryReference.Name), err)
	}
	var owner, name string
	s := repo.Spec
	switch {
	case s.GitHub != nil:
		owner, name = s.GitHub.Owner, s.GitHub.Name
	case s.GitLab != nil:
		owner, name = s.GitLab.Namespace, s.GitLab.Name
	case s.Forgejo != nil:
		owner, name = s.Forgejo.Owner, s.Forgejo.Name
	case s.Gitea != nil:
		owner, name = s.Gitea.Owner, s.Gitea.Name
	case s.Fake != nil:
		owner, name = s.Fake.Owner, s.Fake.Name
	case s.BitbucketCloud != nil:
		owner, name = s.BitbucketCloud.Owner, s.BitbucketCloud.Name
	case s.BitbucketDataCenter != nil:
		owner, name = s.BitbucketDataCenter.Project, s.BitbucketDataCenter.Name
	case s.AzureDevOps != nil:
		owner, name = s.AzureDevOps.Project, s.AzureDevOps.Name
	default:
		return "", fmt.Errorf("failed to get PullRequest name: unsupported git repository type")
	}
	P, A := c.Spec.ProposedBranch, c.Spec.ActiveBranch
	full := owner + "-" + name + "-" + P + "-" + A
	newName := core.SafeNameWithHash(strings.ToLower(sanitize(full)), core.FNV32aHex(repo.Name+":"+P+":"+A))
	legacy := core.SafeName(full)
	if newName == legacy {
		return newName, nil
	}
	n, err := e.r.readPRFresh(ctx, c.Namespace, newName)
	if err != nil {
		return "", err
	}
	if n != nil {
		return newName, nil
	}
	l, err := e.r.readPRFresh(ctx, c.Namespace, legacy)
	if err != nil {
		return "", err
	}
	if l != nil {
		for _, o := range l.OwnerReferences {
			if o.Controller != nil && *o.Controller && o.UID == c.UID {
				return legacy, nil
			}
		}
	}
	return newName, nil
}

func sanitize(s string) string {
	var b strings.Builder
	in := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') {
			b.WriteByte(ch)
			in = false
		} else if !in {
			b.WriteByte('-')
			in = true
		}
	}
	return b.String()
}

// trailerBlock builds the trailer block of CTP-49 for the existing PullRequest ex.
func (e *evaluation) trailerBlock(ex *v1alpha1.PullRequest) string {
	st := &e.c.Status
	kv := map[string]string{
		"Pull-request-id":            ex.Status.ID,
		"Pull-request-source-branch": e.c.Spec.ProposedBranch,
		"Pull-request-target-branch": e.c.Spec.ActiveBranch,
		"Pull-request-creation-time": ex.Status.PRCreationTime.Time.UTC().Format(time.RFC3339),
		"Pull-request-url":           ex.Status.Url,
		"Sha-hydrated-active":        st.Active.Hydrated.Sha,
		"Sha-hydrated-proposed":      st.Proposed.Hydrated.Sha,
		"Sha-dry-active":             st.Active.Dry.Sha,
		"Sha-dry-proposed":           st.Proposed.Dry.Sha,
	}
	add := func(side string, list []v1alpha1.ChangeRequestPolicyCommitStatusPhase) {
		for _, s := range list {
			p := "Commit-status-" + side + "-" + s.Key
			kv[p+"-phase"] = s.Phase
			kv[p+"-url"] = s.Url
			if s.Description != "" {
				b, _ := json.Marshal(s.Description)
				kv[p+"-description"] = string(b)
			}
		}
	}
	add("active", st.Active.CommitStatuses)
	add("proposed", st.Proposed.CommitStatuses)
	keys := make([]string, 0, len(kv))
	for k := range kv {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		b.WriteString(k + ": " + kv[k] + "\n")
	}
	return b.String()
}

// prFields is the set of PullRequest fields the CTP owns (CTP-50, CTP-52).
type prFields struct {
	Labels      map[string]string
	Owner       bool
	Finalizer   bool
	RepoName    string
	Title       string
	Description string
	Source      string
	Target      string
	Message     string
	MergeSha    string
	State       string
	SpecLabels  []string
}

func fieldsOf(pr *v1alpha1.PullRequest, c *v1alpha1.ChangeTransferPolicy) prFields {
	return prFields{
		Labels:      prLabels(c),
		Finalizer:   controllerutil.ContainsFinalizer(pr, core.FinalizerCTPOnPullRequest),
		RepoName:    pr.Spec.RepositoryReference.Name,
		Title:       pr.Spec.Title,
		Description: pr.Spec.Description,
		Source:      pr.Spec.SourceBranch,
		Target:      pr.Spec.TargetBranch,
		Message:     pr.Spec.Commit.Message,
		MergeSha:    pr.Spec.MergeSha,
		State:       pr.Spec.State,
		SpecLabels:  pr.Spec.Labels,
	}
}

func (e *evaluation) applyPR(ctx context.Context, name string, f prFields) (*v1alpha1.PullRequest, error) {
	c := e.c
	u := core.NewApplyObject("PullRequest", c.Namespace, name)
	u.SetLabels(f.Labels)
	md := u.Object["metadata"].(map[string]any)
	md["ownerReferences"] = []any{e.r.rt.OwnerReference(c)}
	if f.Finalizer {
		md["finalizers"] = []any{core.FinalizerCTPOnPullRequest}
	}
	spec := map[string]any{
		"gitRepositoryRef": map[string]any{"name": f.RepoName},
		"title":            f.Title,
		"sourceBranch":     f.Source,
		"targetBranch":     f.Target,
		"mergeSha":         f.MergeSha,
		"state":            f.State,
	}
	if f.Description != "" {
		spec["description"] = f.Description
	}
	if f.Message != "" {
		spec["commit"] = map[string]any{"message": f.Message}
	}
	if len(f.SpecLabels) > 0 {
		ls := make([]any, 0, len(f.SpecLabels))
		for _, l := range f.SpecLabels {
			ls = append(ls, l)
		}
		spec["labels"] = ls
	}
	u.Object["spec"] = spec
	out := &v1alpha1.PullRequest{}
	if err := e.r.rt.ApplyInto(ctx, u, core.FieldManager(fieldManagerKind), out); err != nil {
		return nil, err
	}
	return out, nil
}

var _ = unstructured.Unstructured{}

// ---- CTP-L1 / CTP-L2 -----------------------------------------------------------------------------------------

func labelEnv(c *v1alpha1.ChangeTransferPolicy, ps *v1alpha1.PromotionStrategy) map[string]any {
	return map[string]any{
		"Spec":              c.Spec,
		"Status":            c.Status,
		"PromotionStrategy": ps,
	}
}

func evaluateLabels(c *v1alpha1.ChangeTransferPolicy, ps *v1alpha1.PromotionStrategy) ([]string, error) {
	code := c.Spec.PullRequest.Labels.Expression
	typed := labelEnv(&v1alpha1.ChangeTransferPolicy{}, (*v1alpha1.PromotionStrategy)(nil))
	prog, err := exprlang.CompileTyped("ctp-labels", code, typed)
	if err != nil {
		return nil, fmt.Errorf("failed to compile expression: %w", err)
	}
	res, err := exprlang.Run(prog, labelEnv(c, ps))
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate expression: %w", err)
	}
	list, ok := res.([]any)
	if !ok {
		return nil, fmt.Errorf("expression must return []string, got %s", exprlang.TypeName(res))
	}
	out := make([]string, 0, len(list))
	for i, v := range list {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("expression must return []string, got %s at index %d", exprlang.TypeName(v), i)
		}
		out = append(out, s)
	}
	if err := validateLabels(out); err != nil {
		return nil, fmt.Errorf("expression returned invalid label names: %w", err)
	}
	return out, nil
}

func validateLabels(ls []string) error {
	if len(ls) > 10 {
		return fmt.Errorf("at most 10 labels allowed, got %d", len(ls))
	}
	seen := map[string]bool{}
	for i, l := range ls {
		switch {
		case l == "":
			return fmt.Errorf("label at index %d must not be empty", i)
		case utf8.RuneCountInString(l) > 50:
			return fmt.Errorf("label %s exceeds maximum length of 50 characters", core.Quote(l))
		case strings.ContainsAny(l, "\n\r\x00"):
			return fmt.Errorf("label %s contains invalid characters (newlines and NUL are not allowed)", core.Quote(l))
		case seen[l]:
			return fmt.Errorf("duplicate label %s", core.Quote(l))
		}
		seen[l] = true
	}
	return nil
}

// ---- CTP-55 --------------------------------------------------------------------------------------------------

func (e *evaluation) autoMerge(ctx context.Context) error {
	c := e.c
	st := &c.Status
	for _, s := range st.Proposed.CommitStatuses {
		if s.Phase != v1alpha1.PhaseSuccess {
			return nil
		}
	}
	if c.Spec.AutoMerge != nil && !*c.Spec.AutoMerge {
		return nil
	}
	if e.restorePending || (st.Active.Hydrated.Sha != "" && e.restore.IsRestore && !e.restore.Unblocked) {
		return nil
	}
	prs, err := e.r.listPRs(ctx, c)
	if err != nil {
		return err
	}
	if len(prs) == 0 {
		return nil
	}
	if len(prs) > 1 {
		return tooManyPRs(prs)
	}
	q := &prs[0]
	e.child2 = q
	if q.Status.State != v1alpha1.PullRequestOpen || q.Spec.State != v1alpha1.PullRequestOpen || q.Spec.MergeSha != st.Proposed.Hydrated.Sha {
		return nil
	}
	if q.Status.ID == "" {
		if rc := readyCondition(q); rc != nil && rc.Status == "False" {
			return fmt.Errorf("cannot merge PullRequest without an ID: PullRequest not ready: %s: %s", rc.Reason, rc.Message)
		}
		return fmt.Errorf("cannot merge PullRequest %s without an ID", core.Quote(q.Name))
	}
	// CTP-52: write the whole set of fields as they currently are (the freshest copy we have), plus the change.
	cur := q
	if e.applied != nil && e.applied.Name == q.Name {
		cur = e.applied
	}
	f := fieldsOf(cur, c)
	f.State = v1alpha1.PullRequestMerged
	out, err := e.applyPR(ctx, q.Name, f)
	if err != nil {
		return fmt.Errorf("failed to apply PR %s state to merged: %w", core.Quote(q.Name), err)
	}
	e.child2 = out
	e.r.rt.Events.Event(c, "Normal", "PullRequestMerged", "MergingPullRequest", "Pull Request "+q.Name+" merged")
	return nil
}
