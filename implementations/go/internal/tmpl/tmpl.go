// Package tmpl is the template language of commit-status.md Part 3 (TPL-1 to TPL-10): Go text/template with the
// slim-sprig generic function map minus env/expandenv/getHostByName, plus urlQueryEscape.
package tmpl

import (
	"fmt"
	"net/url"
	"strings"
	"text/template"

	sprig "github.com/go-task/slim-sprig/v3"
)

// FuncMap returns the function set of TPL-9.
func FuncMap() template.FuncMap {
	fm := sprig.GenericFuncMap()
	delete(fm, "env")
	delete(fm, "expandenv")
	delete(fm, "getHostByName")
	fm["urlQueryEscape"] = url.QueryEscape
	return template.FuncMap(fm)
}

var validOptions = map[string]bool{
	"missingkey=default": true,
	"missingkey=invalid": true,
	"missingkey=zero":    true,
	"missingkey=error":   true,
}

// Parse parses text with the given options (TPL-4). Errors start with `failed to parse template: `.
func Parse(text string, options []string) (*template.Template, error) {
	for _, o := range options {
		if !validOptions[o] {
			return nil, fmt.Errorf("failed to parse template: unsupported template option %q", o)
		}
	}
	t := template.New("tpl").Funcs(FuncMap())
	if len(options) > 0 {
		t = t.Option(options...)
	}
	t, err := t.Parse(text)
	if err != nil {
		return nil, fmt.Errorf("failed to parse template: %w", err)
	}
	return t, nil
}

// Render parses and executes text with data root `data` (TPL-6 errors: `failed to parse template: <cause>`,
// `failed to execute template: <cause>`).
func Render(text string, data any, options ...string) (string, error) {
	t, err := Parse(text, options)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	if err := t.Execute(&b, data); err != nil {
		return "", fmt.Errorf("failed to execute template: %w", err)
	}
	return b.String(), nil
}
