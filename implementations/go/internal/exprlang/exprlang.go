// Package exprlang is the expression language of commit-status.md Part 4 (EXPR-1 to EXPR-23): expr-lang/expr
// v1.17. Compiled programs are cached by (use, expression text) (EXPR-22).
package exprlang

import (
	"fmt"
	"sync"

	"github.com/expr-lang/expr"
	"github.com/expr-lang/expr/vm"
)

type cacheKey struct{ use, code string }

var (
	mu    sync.Mutex
	cache = map[cacheKey]*vm.Program{}
)

// CompileUntyped compiles code for an untyped environment (EXPR-12: unknown identifiers evaluate to nil; member
// access on objects is checked at run time). Extra options (for example expr.Function) may be passed; when they
// are, use must identify them (the cache key is (use, code)). Errors are returned as expr reports them; callers
// add the `failed to compile expression: ` prefix their spec gives.
func CompileUntyped(use, code string, opts ...expr.Option) (*vm.Program, error) {
	return compile(cacheKey{"untyped/" + use, code}, code, append([]expr.Option{expr.AllowUndefinedVariables()}, opts...)...)
}

// CompileTyped compiles code against a typed environment (EXPR-21): env is a struct or a map whose values carry
// the declared types (use a typed nil pointer for a nil object, e.g. (*v1alpha1.PromotionStrategy)(nil)).
// Unknown variables and fields are compile errors. use must identify the environment's shape (it is part of the
// cache key), e.g. "ctp-labels" or "gcs".
func CompileTyped(use, code string, env any, opts ...expr.Option) (*vm.Program, error) {
	return compile(cacheKey{"typed/" + use, code}, code, append([]expr.Option{expr.Env(env)}, opts...)...)
}

func compile(k cacheKey, code string, opts ...expr.Option) (*vm.Program, error) {
	mu.Lock()
	p, ok := cache[k]
	mu.Unlock()
	if ok {
		return p, nil
	}
	p, err := expr.Compile(code, opts...)
	if err != nil {
		return nil, err
	}
	mu.Lock()
	if len(cache) > 5000 {
		cache = map[cacheKey]*vm.Program{}
	}
	cache[k] = p
	mu.Unlock()
	return p, nil
}

// Run runs a compiled program (errors as expr reports them; callers add `failed to evaluate expression: `).
func Run(p *vm.Program, env any) (any, error) {
	return expr.Run(p, env)
}

// TypeName returns the Go type name used in "expression must return []string, got <type>" messages
// (`<nil>` for nil).
func TypeName(v any) string {
	if v == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%T", v)
}
