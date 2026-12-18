package webrequest

import (
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strings"

	"github.com/expr-lang/expr"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"

	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/api/v1alpha1"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/exprlang"
	"github.com/zachaller/gitops-promoter-spec-dev/implementations/go/internal/tmpl"
)

// NamespaceMetadata is the WRCS-4 value (TPL/EXPR field names Labels, Annotations).
type NamespaceMetadata struct {
	Labels      map[string]string
	Annotations map[string]string
}

// Data is the template data and the base of the expression environment (WRCS-12, WRCS-33, WRCS-43).
type Data struct {
	Branch                 string
	Phase                  string
	PromotionStrategy      *v1alpha1.PromotionStrategy
	WebRequestCommitStatus *v1alpha1.WebRequestCommitStatus
	NamespaceMetadata      NamespaceMetadata
	TriggerOutput          map[string]any
	ResponseOutput         map[string]any
	SuccessOutput          map[string]any
	TriggerVariables       map[string]any
	SuccessVariables       map[string]any
	HTTPRequestVariables   map[string]any
}

// env builds the untyped expression environment of WRCS-46 from d (Variables, Response and the
// httpRequestVariables extras are added by the callers).
func (d *Data) env() map[string]any {
	return map[string]any{
		"Branch":                 d.Branch,
		"Phase":                  d.Phase,
		"PromotionStrategy":      d.PromotionStrategy,
		"WebRequestCommitStatus": d.WebRequestCommitStatus,
		"NamespaceMetadata":      d.NamespaceMetadata,
		"TriggerOutput":          d.TriggerOutput,
		"ResponseOutput":         d.ResponseOutput,
		"SuccessOutput":          d.SuccessOutput,
	}
}

// run compiles (cached) and runs an untyped expression.
func run(use, code string, env map[string]any, opts ...expr.Option) (any, error) {
	p, err := exprlang.CompileUntyped(use, code, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to compile expression %q: %w", code, err)
	}
	out, err := exprlang.Run(p, env)
	if err != nil {
		return nil, fmt.Errorf("failed to evaluate expression %q: %w", code, err)
	}
	return out, nil
}

func typeName(v any) string {
	if v == nil {
		return "nil"
	}
	return fmt.Sprintf("%T", v)
}

// asMap converts an expression result to map[string]any (nil, false when it is not a map).
func asMap(v any) (map[string]any, bool) {
	switch m := v.(type) {
	case map[string]any:
		return m, true
	case map[string]string:
		out := make(map[string]any, len(m))
		for k, x := range m {
			out[k] = x
		}
		return out, true
	}
	return nil, false
}

// runMap runs an expression that must return a map; what names the expression in the error.
func runMap(use, what, code string, env map[string]any, opts ...expr.Option) (map[string]any, error) {
	out, err := run(use, code, env, opts...)
	if err != nil {
		return nil, err
	}
	m, ok := asMap(out)
	if !ok {
		return nil, fmt.Errorf("%s expression must return a map/object, got %s", what, typeName(out))
	}
	return m, nil
}

// toJSON stores an output map (absent when nil).
func toJSON(m map[string]any) *apiextensionsv1.JSON {
	if m == nil {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return &apiextensionsv1.JSON{Raw: b}
}

// fromJSON reads a stored output (nil when absent or not an object; numbers are floats).
func fromJSON(j *apiextensionsv1.JSON) map[string]any {
	if j == nil || len(j.Raw) == 0 {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(j.Raw, &m); err != nil {
		return nil
	}
	return m
}

// urlValuesEncode implements WRCS-41's function.
func urlValuesEncode(params ...any) (any, error) {
	if len(params) != 1 {
		return nil, fmt.Errorf("urlValuesEncode expects one argument")
	}
	m, ok := asMap(params[0])
	if !ok {
		if params[0] == nil {
			return "", nil
		}
		return nil, fmt.Errorf("urlValuesEncode expects a map, got %s", typeName(params[0]))
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(text(m[k])))
	}
	return strings.Join(parts, "&"), nil
}

// text prints a value like the template language does (TPL-5) for the common scalar kinds.
func text(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return fmt.Sprint(x)
	default:
		return fmt.Sprint(x)
	}
}

var urlValuesEncodeOpt = expr.Function("urlValuesEncode", urlValuesEncode)

// render renders a template with no options (WRCS-20, WRCS-43).
func render(text string, d *Data) (string, error) {
	return tmpl.Render(text, d)
}

// phase string checks (WRCS-45).
func phaseString(v any, def string) (string, error) {
	if v == nil {
		return def, nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("phase must be a string, got %s", typeName(v))
	}
	switch s {
	case "":
		return def, nil
	case v1alpha1.PhaseSuccess, v1alpha1.PhasePending, v1alpha1.PhaseFailure:
		return s, nil
	}
	return "", fmt.Errorf("unrecognized phase %q, must be one of: success, pending, failure", s)
}

// successResult is the outcome of the success expression.
type successResult struct {
	defaultPhase string
	perBranch    map[string]string
}

// readEnvironmentsResult reads the success expression's result in the environments context.
func readEnvironmentsResult(v any) (string, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return v1alpha1.PhaseSuccess, nil
		}
		return v1alpha1.PhasePending, nil
	}
	m, ok := asMap(v)
	if !ok {
		return "", fmt.Errorf("validation expression must return a boolean or an object, got %s", typeName(v))
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == "defaultPhase" || k == "environments" {
			return "", fmt.Errorf("validation expression object must be { phase } in environments context, got key %q, which is only supported with mode.context: promotionstrategy", k)
		}
	}
	return phaseString(m["phase"], v1alpha1.PhasePending)
}

// readPromotionStrategyResult reads the success expression's result in the promotionstrategy context.
func readPromotionStrategyResult(v any) (*successResult, error) {
	if b, ok := v.(bool); ok {
		if b {
			return &successResult{defaultPhase: v1alpha1.PhaseSuccess}, nil
		}
		return &successResult{defaultPhase: v1alpha1.PhasePending}, nil
	}
	m, ok := asMap(v)
	if !ok {
		return nil, fmt.Errorf("validation expression must return a boolean or an object, got %s", typeName(v))
	}
	def, err := phaseString(m["defaultPhase"], v1alpha1.PhasePending)
	if err != nil {
		return nil, fmt.Errorf("validation expression defaultPhase: %w", err)
	}
	res := &successResult{defaultPhase: def, perBranch: map[string]string{}}
	envs := m["environments"]
	if envs == nil {
		return res, nil
	}
	list, ok := envs.([]any)
	if !ok {
		return nil, fmt.Errorf("validation expression environments must be a list, got %s", typeName(envs))
	}
	for i, item := range list {
		em, ok := asMap(item)
		if !ok {
			return nil, fmt.Errorf("validation expression environments[%d]: must be an object, got %s", i, typeName(item))
		}
		bv := em["branch"]
		b, ok := bv.(string)
		if bv != nil && !ok {
			return nil, fmt.Errorf("validation expression environments[%d]: branch must be a string, got %s", i, typeName(bv))
		}
		if b == "" {
			return nil, fmt.Errorf("validation expression environments[%d]: branch is required", i)
		}
		if _, dup := res.perBranch[b]; dup {
			return nil, fmt.Errorf("validation expression environments[%d]: duplicate branch %q", i, b)
		}
		p, err := phaseString(em["phase"], def)
		if err != nil {
			return nil, fmt.Errorf("validation expression environments[%d]: %w", i, err)
		}
		res.perBranch[b] = p
	}
	return res, nil
}

// aggregate implements WRCS-33's aggregate phase.
func aggregate(list []v1alpha1.BranchPhase) string {
	if len(list) == 0 {
		return v1alpha1.PhasePending
	}
	all := true
	for _, p := range list {
		if p.Phase == v1alpha1.PhaseFailure {
			return v1alpha1.PhaseFailure
		}
		if p.Phase != v1alpha1.PhaseSuccess {
			all = false
		}
	}
	if all {
		return v1alpha1.PhaseSuccess
	}
	return v1alpha1.PhasePending
}
