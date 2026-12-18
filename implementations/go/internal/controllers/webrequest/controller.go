// Package webrequest is the WebRequestCommitStatus controller (web-request-commit-status.md), owned by module M4.
package webrequest

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/controllers/gates"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/core"
)

// Setup registers the WebRequestCommitStatus controller with rt.Mgr.
func Setup(rt *core.Runtime) error {
	r := &reconciler{rt: rt}
	return ctrl.NewControllerManagedBy(rt.Mgr).
		Named("webrequestcommitstatus").
		For(&v1alpha1.WebRequestCommitStatus{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.PromotionStrategy{}, gates.PSHandler(r.refs), builder.WithPredicates(gates.PSPredicate(
			func(o, n *v1alpha1.PromotionStrategy) bool {
				return gates.GenerationChanged(o, n) || !reflect.DeepEqual(o.Status.Environments, n.Status.Environments)
			}))).
		Watches(&v1alpha1.CommitStatus{}, gates.ChildHandler(rt, core.KindWebRequestCommitStatus, func() core.Object { return &v1alpha1.WebRequestCommitStatus{} }), builder.WithPredicates(gates.ChildReadyPredicate())).
		WatchesRawSource(rt.Trigger(core.KindWebRequestCommitStatus).Source()).
		WithOptions(rt.ControllerOptions(core.SectionWebRequestCommitStatus)).
		Complete(r)
}

type reconciler struct{ rt *core.Runtime }

func (r *reconciler) refs(ctx context.Context, ns string) ([]gates.Ref, error) {
	l := &v1alpha1.WebRequestCommitStatusList{}
	if err := r.rt.Client.List(ctx, l, client.InNamespace(ns)); err != nil {
		return nil, err
	}
	out := make([]gates.Ref, 0, len(l.Items))
	for _, x := range l.Items {
		out = append(out, gates.Ref{Namespace: x.Namespace, Name: x.Name, PromotionStrategy: x.Spec.PromotionStrategyRef.Name})
	}
	return out, nil
}

func (r *reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := &v1alpha1.WebRequestCommitStatus{}
	if found, err := gates.GetFresh(ctx, r.rt, req.NamespacedName, obj); err != nil || !found {
		return ctrl.Result{}, err
	}
	orig := obj.DeepCopy()
	ev := gates.NewEval(r.rt, gates.WebRequest, obj)
	e := &evaluation{r: r, w: obj, orig: orig, ev: ev, now: time.Now()}
	requeue, err := e.run(ctx)
	var child *core.Ready
	if err == nil {
		child = ev.Readiness()
	}
	if werr := r.rt.WriteStatus(ctx, orig, obj, err, child); werr != nil {
		return ctrl.Result{}, werr
	}
	return ctrl.Result{RequeueAfter: requeue}, nil
}

// evaluation is one evaluation of a WRCS.
type evaluation struct {
	r    *reconciler
	w    *v1alpha1.WebRequestCommitStatus // status is rewritten
	orig *v1alpha1.WebRequestCommitStatus // as read at the start
	ev   *gates.Eval
	ps   *v1alpha1.PromotionStrategy
	nm   NamespaceMetadata
	now  time.Time
	key  string
}

func (e *evaluation) requeue() time.Duration {
	s := e.orig.Spec.Mode
	str, def := "", time.Minute
	if s.Polling != nil {
		str = s.Polling.Interval
	} else if s.Trigger != nil {
		str = s.Trigger.RequeueDuration
	}
	if str == "" {
		return def
	}
	d, err := core.ParseDuration(str)
	if err != nil || d <= 0 {
		return def
	}
	return d
}

func phasesOf(st *v1alpha1.WebRequestCommitStatusStatus) ([]string, map[string]string) {
	m := map[string]string{}
	var order []string
	add := func(b, p string) {
		if _, ok := m[b]; !ok {
			order = append(order, b)
		}
		m[b] = p
	}
	for _, x := range st.Environments {
		add(x.Branch, x.Phase)
	}
	if st.PromotionStrategyContext != nil {
		for _, x := range st.PromotionStrategyContext.PhasePerBranch {
			add(x.Branch, x.Phase)
		}
	}
	return order, m
}

func (e *evaluation) run(ctx context.Context) (time.Duration, error) {
	r := e.r
	w := e.w
	if err := r.rt.CheckInstanceID(ctx); err != nil {
		return 0, err
	}
	ps, err := gates.GetPromotionStrategy(ctx, r.rt, w.Namespace, w.Spec.PromotionStrategyRef.Name)
	if err != nil {
		return 0, err
	}
	e.ps = ps
	e.key = w.Spec.Key
	// WRCS-4
	cc, err := r.rt.LiveConfig(ctx)
	if err != nil {
		return 0, err
	}
	e.nm = NamespaceMetadata{Labels: map[string]string{}, Annotations: map[string]string{}}
	if cc.Spec.WebRequestCommitStatus.NamespaceMetadata != "Disabled" {
		ns := &corev1.Namespace{}
		if err := r.rt.Client.Get(ctx, types.NamespacedName{Name: w.Namespace}, ns); err != nil {
			return 0, fmt.Errorf("failed to get namespace %q: %w", w.Namespace, err)
		}
		for k, v := range ns.Labels {
			e.nm.Labels[k] = v
		}
		for k, v := range ns.Annotations {
			e.nm.Annotations[k] = v
		}
	}
	// WRCS-5
	_, prevPhases := phasesOf(&e.orig.Status)
	var requeue time.Duration
	if w.Spec.Mode.Context == "promotionstrategy" {
		requeue, err = e.promotionStrategyContext(ctx)
	} else {
		requeue, err = e.environmentsContext(ctx)
	}
	if err != nil {
		return 0, err
	}
	// WRCS-7
	order, newPhases := phasesOf(&w.Status)
	for _, b := range order {
		gates.PhaseChanged(r.rt, w, e.key, b, prevPhases[b], newPhases[b])
	}
	if err := e.ev.DeleteOrphans(ctx); err != nil {
		return 0, err
	}
	return requeue, nil
}

func (e *evaluation) reportOn() string {
	if e.w.Spec.ReportOn == "" {
		return "proposed"
	}
	return e.w.Spec.ReportOn
}

type target struct {
	branch     string
	currentSha string
}

// targets implements the checks of WRCS-10.
func (e *evaluation) targets() ([]target, error) {
	ro := e.reportOn()
	var out []target
	for _, env := range gates.Applicable(e.ps, e.w.Spec.Key, ro) {
		st := gates.StatusFor(e.ps, env.Branch)
		if st == nil {
			return nil, fmt.Errorf("environment %q not found in PromotionStrategy status", env.Branch)
		}
		sha := st.Proposed.Hydrated.Sha
		if ro == "active" {
			sha = st.Active.Hydrated.Sha
		}
		if sha == "" {
			return nil, fmt.Errorf("no SHA available for environment %q (reportOn: %q)", env.Branch, ro)
		}
		out = append(out, target{branch: env.Branch, currentSha: sha})
	}
	return out, nil
}

func (e *evaluation) baseData() Data {
	return Data{
		PromotionStrategy:      e.ps,
		WebRequestCommitStatus: e.orig,
		NamespaceMetadata:      e.nm,
	}
}

// outcome is the result of WRCS-14 steps 1 and 2.
type outcome struct {
	result           any // raw success expression result
	lastRequest      v1alpha1.WebRequestLastRequest
	triggerOutput    map[string]any
	responseOutput   map[string]any
	successOutput    map[string]any
	triggerVariables map[string]any
	successVariables map[string]any
}

// decideAndRun implements WRCS-40 to WRCS-42 for data d with the previous lastRequest and responseOutput.
func (e *evaluation) decideAndRun(ctx context.Context, d *Data, prevLast *v1alpha1.WebRequestLastRequest, prevResp map[string]any) (*outcome, error) {
	spec := &e.orig.Spec
	out := &outcome{}
	fire := true
	if spec.Mode.Polling != nil {
		if prevLast != nil && !prevLast.Time.IsZero() {
			iv := time.Minute
			if spec.Mode.Polling.Interval != "" {
				if x, err := core.ParseDuration(spec.Mode.Polling.Interval); err == nil {
					iv = x
				}
			}
			if e.now.Sub(prevLast.Time.Time) < iv {
				fire = false
			}
		}
	} else if t := spec.Mode.Trigger; t != nil {
		env := d.env()
		if t.When.Variables != nil && t.When.Variables.Expression != "" {
			m, err := runMap("wrcs", "when.variables", t.When.Variables.Expression, env)
			if err != nil {
				return nil, err
			}
			out.triggerVariables = m
			env["Variables"] = m
		}
		res, err := run("wrcs", t.When.Expression, env)
		if err != nil {
			return nil, err
		}
		b, ok := res.(bool)
		if !ok {
			return nil, fmt.Errorf("trigger when expression must return a boolean, got %s", typeName(res))
		}
		fire = b
		if t.When.Output != nil && t.When.Output.Expression != "" {
			m, err := runMap("wrcs", "when.output", t.When.Output.Expression, env)
			if err != nil {
				return nil, err
			}
			out.triggerOutput = m
		}
	}
	d.TriggerVariables = out.triggerVariables
	var resp map[string]any
	if fire {
		// WRCS-41
		rd := *d
		rd.SuccessVariables = nil
		if hv := spec.HTTPRequest.HTTPRequestVariables; hv != nil && hv.Expression != "" {
			env := rd.env()
			env["TriggerVariables"] = out.triggerVariables
			m, err := runMap("wrcs-httpvars", "httpRequestVariables", hv.Expression, env, urlValuesEncodeOpt)
			if err != nil {
				return nil, err
			}
			rd.HTTPRequestVariables = m
		}
		rq, err := renderRequest(&spec.HTTPRequest, &rd)
		if err != nil {
			return nil, err
		}
		hr, err := e.r.execute(ctx, e.orig, e.ps, rq)
		if err != nil {
			e.r.rt.Events.Warning(e.w, "WebRequestFailed", fmt.Sprintf("HTTP request for commit status %q failed: %s", e.key, err.Error()))
			return nil, fmt.Errorf("HTTP request for commit status %q failed: %w", e.key, err)
		}
		resp = hr.asMap()
		if spec.Mode.Trigger != nil && spec.Mode.Trigger.Response != nil && spec.Mode.Trigger.Response.Output != nil &&
			spec.Mode.Trigger.Response.Output.Expression != "" {
			m, err := runMap("wrcs", "response.output", spec.Mode.Trigger.Response.Output.Expression, map[string]any{"Response": resp})
			if err != nil {
				return nil, err
			}
			out.responseOutput = m
			d.ResponseOutput = m
		}
		out.lastRequest = v1alpha1.WebRequestLastRequest{Method: rq.method, Url: rq.url, Time: metav1.NewTime(e.now), ResponseStatusCode: hr.StatusCode}
	} else {
		// WRCS-42
		if prevLast != nil {
			out.lastRequest = *prevLast
		}
		out.responseOutput = prevResp
	}
	// WRCS-45
	env := d.env()
	if resp != nil {
		env["Response"] = resp
	} else {
		env["Response"] = nil
	}
	if v := spec.Success.When.Variables; v != nil && v.Expression != "" {
		m, err := runMap("wrcs", "success.when.variables", v.Expression, env)
		if err != nil {
			return nil, err
		}
		out.successVariables = m
		env["Variables"] = m
	}
	res, err := run("wrcs", spec.Success.When.Expression, env)
	if err != nil {
		return nil, err
	}
	out.result = res
	if o := spec.Success.When.Output; o != nil && o.Expression != "" {
		m, err := runMap("wrcs", "success.when.output", o.Expression, env)
		if err != nil {
			return nil, err
		}
		out.successOutput = m
	}
	return out, nil
}

// successVariablesOnly evaluates success.when.variables with Response = nil (WRCS-13, WRCS-32); nil on failure.
func (e *evaluation) successVariablesOnly(d *Data) map[string]any {
	v := e.orig.Spec.Success.When.Variables
	if v == nil || v.Expression == "" {
		return nil
	}
	env := d.env()
	env["Response"] = nil
	m, err := runMap("wrcs", "success.when.variables", v.Expression, env)
	if err != nil {
		return nil
	}
	return m
}

// writeChild implements WRCS-20.
func (e *evaluation) writeChild(ctx context.Context, b, sha, phase string, d *Data) error {
	td := *d
	td.HTTPRequestVariables = nil
	desc, u := "", ""
	var err error
	if e.orig.Spec.DescriptionTemplate != "" {
		if desc, err = render(e.orig.Spec.DescriptionTemplate, &td); err != nil {
			return fmt.Errorf("failed to render description template: %w", err)
		}
	}
	if e.orig.Spec.UrlTemplate != "" {
		if u, err = render(e.orig.Spec.UrlTemplate, &td); err != nil {
			return fmt.Errorf("failed to render URL template: %w", err)
		}
	}
	_, err = e.ev.Write(ctx, gates.Child{
		Branch:      b,
		Key:         e.key,
		Name:        e.key + "/" + b,
		GitRepo:     e.ps.Spec.RepositoryReference.Name,
		Sha:         sha,
		Phase:       phase,
		Description: desc,
		URL:         u,
		PublishTo:   gates.CopyPublishTo(e.orig.Spec.PublishTo),
	})
	return err
}

// ---- environments context (WRCS-10 to WRCS-15) -----------------------------------------------------------------

func (e *evaluation) environmentsContext(ctx context.Context) (time.Duration, error) {
	targets, err := e.targets()
	if err != nil {
		return 0, err
	}
	prevBy := map[string]*v1alpha1.WebRequestEnvironmentStatus{}
	for i := range e.orig.Status.Environments {
		p := &e.orig.Status.Environments[i]
		prevBy[p.Branch] = p
	}
	e.w.Status.PromotionStrategyContext = nil
	envs := []v1alpha1.WebRequestEnvironmentStatus{}
	for i, t := range targets {
		if err := e.oneEnvironment(ctx, t, prevBy[t.branch], &envs); err != nil {
			// WRCS-15
			for _, rest := range targets[i:] {
				if p := prevBy[rest.branch]; p != nil {
					envs = append(envs, *p.DeepCopy())
				}
			}
			e.w.Status.Environments = envs
			return 0, err
		}
	}
	e.w.Status.Environments = envs
	return e.requeue(), nil
}

func (e *evaluation) oneEnvironment(ctx context.Context, t target, prev *v1alpha1.WebRequestEnvironmentStatus, envs *[]v1alpha1.WebRequestEnvironmentStatus) error {
	spec := &e.orig.Spec
	d := e.baseData()
	d.Branch = t.branch
	var prevLast *v1alpha1.WebRequestLastRequest
	var prevResp map[string]any
	if prev != nil {
		d.Phase = prev.Phase
		d.TriggerOutput = fromJSON(prev.TriggerOutput)
		d.ResponseOutput = fromJSON(prev.ResponseOutput)
		d.SuccessOutput = fromJSON(prev.SuccessOutput)
		pl := prev.LastRequest
		prevLast = &pl
		prevResp = d.ResponseOutput
	}
	// WRCS-13
	if spec.Mode.Polling != nil && e.reportOn() == "proposed" && prev != nil && prev.Phase == v1alpha1.PhaseSuccess &&
		prev.LastSuccessfulSha == t.currentSha {
		*envs = append(*envs, *prev.DeepCopy())
		d.SuccessVariables = e.successVariablesOnly(&d)
		return e.writeChild(ctx, t.branch, t.currentSha, v1alpha1.PhaseSuccess, &d)
	}
	o, err := e.decideAndRun(ctx, &d, prevLast, prevResp)
	if err != nil {
		return err
	}
	phase, err := readEnvironmentsResult(o.result)
	if err != nil {
		return err
	}
	lss := ""
	if prev != nil {
		lss = prev.LastSuccessfulSha
	}
	if phase == v1alpha1.PhaseSuccess {
		lss = t.currentSha
	}
	*envs = append(*envs, v1alpha1.WebRequestEnvironmentStatus{
		Branch:            t.branch,
		ReportedSha:       t.currentSha,
		LastSuccessfulSha: lss,
		Phase:             phase,
		LastRequest:       o.lastRequest,
		TriggerOutput:     toJSON(o.triggerOutput),
		ResponseOutput:    toJSON(o.responseOutput),
		SuccessOutput:     toJSON(o.successOutput),
	})
	// WRCS-14 step 5
	d.Phase = phase
	if o.triggerOutput != nil {
		d.TriggerOutput = o.triggerOutput
	}
	if o.responseOutput != nil {
		d.ResponseOutput = o.responseOutput
	}
	if o.successOutput != nil {
		d.SuccessOutput = o.successOutput
	}
	d.TriggerVariables = o.triggerVariables
	d.SuccessVariables = o.successVariables
	return e.writeChild(ctx, t.branch, t.currentSha, phase, &d)
}

// ---- promotionstrategy context (WRCS-30 to WRCS-34) ------------------------------------------------------------

func (e *evaluation) promotionStrategyContext(ctx context.Context) (time.Duration, error) {
	spec := &e.orig.Spec
	if len(gates.Applicable(e.ps, spec.Key, e.reportOn())) == 0 {
		e.w.Status.Environments = nil
		e.w.Status.PromotionStrategyContext = nil
		return 0, nil
	}
	targets, err := e.targets()
	if err != nil {
		return 0, err
	}
	prev := e.orig.Status.PromotionStrategyContext
	// WRCS-32
	if spec.Mode.Polling != nil && e.reportOn() == "proposed" && prev != nil && len(prev.LastSuccessfulShas) > 0 {
		phases := map[string]string{}
		for _, p := range prev.PhasePerBranch {
			phases[p.Branch] = p.Phase
		}
		shas := map[string]string{}
		for _, s := range prev.LastSuccessfulShas {
			shas[s.Branch] = s.LastSuccessfulSha
		}
		all := true
		for _, t := range targets {
			if phases[t.branch] != v1alpha1.PhaseSuccess || shas[t.branch] != t.currentSha {
				all = false
				break
			}
		}
		if all {
			d := e.baseData()
			d.Phase = v1alpha1.PhaseSuccess
			d.TriggerOutput = fromJSON(prev.TriggerOutput)
			d.ResponseOutput = fromJSON(prev.ResponseOutput)
			d.SuccessOutput = fromJSON(prev.SuccessOutput)
			d.SuccessVariables = e.successVariablesOnly(&d)
			for _, t := range targets {
				bd := d
				bd.Branch = t.branch
				if err := e.writeChild(ctx, t.branch, t.currentSha, v1alpha1.PhaseSuccess, &bd); err != nil {
					return 0, err
				}
			}
			e.w.Status.Environments = nil
			return e.requeue(), nil
		}
	}
	// WRCS-33
	d := e.baseData()
	var prevLast *v1alpha1.WebRequestLastRequest
	var prevResp map[string]any
	if prev != nil {
		d.Phase = aggregate(prev.PhasePerBranch)
		d.TriggerOutput = fromJSON(prev.TriggerOutput)
		d.ResponseOutput = fromJSON(prev.ResponseOutput)
		d.SuccessOutput = fromJSON(prev.SuccessOutput)
		pl := prev.LastRequest
		prevLast = &pl
		prevResp = d.ResponseOutput
	}
	o, err := e.decideAndRun(ctx, &d, prevLast, prevResp)
	if err != nil {
		return 0, err
	}
	res, err := readPromotionStrategyResult(o.result)
	if err != nil {
		return 0, err
	}
	// WRCS-34
	phaseOf := func(b string) string {
		if p, ok := res.perBranch[b]; ok {
			return p
		}
		return res.defaultPhase
	}
	lss := map[string]string{}
	if prev != nil {
		for _, s := range prev.LastSuccessfulShas {
			lss[s.Branch] = s.LastSuccessfulSha
		}
	}
	var ppb []v1alpha1.BranchPhase
	for _, t := range targets {
		p := phaseOf(t.branch)
		ppb = append(ppb, v1alpha1.BranchPhase{Branch: t.branch, Phase: p})
		if p == v1alpha1.PhaseSuccess {
			lss[t.branch] = t.currentSha
		}
	}
	sort.SliceStable(ppb, func(i, j int) bool { return ppb[i].Branch < ppb[j].Branch })
	var lssList []v1alpha1.BranchLastSuccessfulSha
	for b, s := range lss {
		lssList = append(lssList, v1alpha1.BranchLastSuccessfulSha{Branch: b, LastSuccessfulSha: s})
	}
	sort.Slice(lssList, func(i, j int) bool { return lssList[i].Branch < lssList[j].Branch })
	e.w.Status.Environments = nil
	e.w.Status.PromotionStrategyContext = &v1alpha1.PromotionStrategyContextStatus{
		PhasePerBranch:     ppb,
		LastRequest:        o.lastRequest,
		TriggerOutput:      toJSON(o.triggerOutput),
		ResponseOutput:     toJSON(o.responseOutput),
		SuccessOutput:      toJSON(o.successOutput),
		LastSuccessfulShas: lssList,
	}
	if o.triggerOutput != nil {
		d.TriggerOutput = o.triggerOutput
	}
	if o.responseOutput != nil {
		d.ResponseOutput = o.responseOutput
	}
	if o.successOutput != nil {
		d.SuccessOutput = o.successOutput
	}
	d.TriggerVariables = o.triggerVariables
	d.SuccessVariables = o.successVariables
	for _, t := range targets {
		bd := d
		bd.Branch = t.branch
		bd.Phase = phaseOf(t.branch)
		if err := e.writeChild(ctx, t.branch, t.currentSha, bd.Phase, &bd); err != nil {
			return 0, err
		}
	}
	return e.requeue(), nil
}
