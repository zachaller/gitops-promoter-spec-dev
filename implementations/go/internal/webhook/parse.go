package webhook

import (
	"bytes"
	"encoding/json"
	"net/http"
)

type provider int

const (
	providerNone provider = iota
	providerGitHub
	providerGitLab
	providerForgejo
	providerGitea
	providerBitbucketCloud
	providerBitbucketDataCenter
	providerAzureDevOps
)

// hasHeader: header names are case-insensitive; a header counts only if a value is non-empty (WH-4).
func hasHeader(h http.Header, name string) bool {
	for _, v := range h.Values(name) {
		if v != "" {
			return true
		}
	}
	return false
}

// detectFromHeaders is rows 1 to 6 of WH-10.
func detectFromHeaders(h http.Header) provider {
	switch {
	case hasHeader(h, "X-GitHub-Event") || hasHeader(h, "X-GitHub-Delivery"):
		return providerGitHub
	case hasHeader(h, "X-Gitlab-Event") || hasHeader(h, "X-Gitlab-Token"):
		return providerGitLab
	case hasHeader(h, "X-Forgejo-Event"):
		return providerForgejo
	case hasHeader(h, "X-Gitea-Event"):
		return providerGitea
	case hasHeader(h, "X-Hook-UUID"):
		return providerBitbucketCloud
	case hasHeader(h, "X-Event-Key"):
		return providerBitbucketDataCenter
	}
	return providerNone
}

// isAzureDevOpsBody is row 7 of WH-10: a JSON object with top-level fields eventType and publisherId.
func isAzureDevOpsBody(body []byte) bool {
	obj, ok := asObject(body)
	if !ok {
		return false
	}
	_, a := obj["eventType"]
	_, b := obj["publisherId"]
	return a && b
}

func asObject(raw []byte) (map[string]json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, false
	}
	return m, true
}

func asArray(raw []byte) ([]json.RawMessage, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, false
	}
	var a []json.RawMessage
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, false
	}
	return a, true
}

// field returns obj[path[0]][path[1]]... and whether it is present (even as null).
func field(raw []byte, path ...string) (json.RawMessage, bool) {
	cur := json.RawMessage(raw)
	for _, k := range path {
		obj, ok := asObject(cur)
		if !ok {
			return nil, false
		}
		v, ok := obj[k]
		if !ok {
			return nil, false
		}
		cur = v
	}
	return cur, true
}

// firstElem returns the first element of a non-empty JSON array.
func firstElem(raw []byte) (json.RawMessage, bool) {
	a, ok := asArray(raw)
	if !ok || len(a) == 0 {
		return nil, false
	}
	return a[0], true
}

// text reads a value as WH-11 says: strings as their value, null as empty, anything else as its JSON text.
func text(raw []byte) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return buf.String()
	}
	return string(raw)
}

// beforeSHA is WH-11; "" when the body is not a push event of that provider (WH-6).
func beforeSHA(p provider, body []byte) string {
	if _, ok := asObject(body); !ok {
		return ""
	}
	switch p {
	case providerGitHub, providerGitea, providerForgejo:
		if _, ok := field(body, "pusher"); !ok {
			return ""
		}
		v, ok := field(body, "before")
		if !ok {
			return ""
		}
		return text(v)
	case providerGitLab:
		if _, ok := field(body, "user_name"); !ok {
			return ""
		}
		v, ok := field(body, "before")
		if !ok {
			return ""
		}
		return text(v)
	case providerBitbucketCloud:
		if _, ok := field(body, "actor"); !ok {
			return ""
		}
		changes, ok := field(body, "push", "changes")
		if !ok {
			return ""
		}
		first, ok := firstElem(changes)
		if !ok {
			return ""
		}
		v, _ := field(first, "old", "target", "hash")
		return text(v)
	case providerBitbucketDataCenter:
		if _, ok := field(body, "eventKey"); !ok {
			return ""
		}
		changes, ok := field(body, "changes")
		if !ok {
			return ""
		}
		first, ok := firstElem(changes)
		if !ok {
			return ""
		}
		v, _ := field(first, "fromHash")
		return text(v)
	case providerAzureDevOps:
		updates, ok := field(body, "resource", "refUpdates")
		if !ok {
			return ""
		}
		first, ok := firstElem(updates)
		if !ok {
			return ""
		}
		v, _ := field(first, "oldObjectId")
		return text(v)
	}
	return ""
}
