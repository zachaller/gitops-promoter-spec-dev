package scmserver

import (
	"encoding/json"
	"net/url"
	"strings"
)

// Pull request operations of the specs (scm.md), as tagged on RequestRecord.Op.
const (
	OpFindOpen = "find-open"
	OpGet      = "get"
	OpCreate   = "create"
	OpUpdate   = "update"
	OpMerge    = "merge"
	OpClose    = "close"
	OpLabels   = "labels"
)

// classifyOp names the pull request operation a provider request belongs to, from its matched route pattern and,
// where one route serves several operations (GitHub, Gitea and Forgejo PATCH; GitLab PUT; Azure DevOps PATCH), its
// JSON body. It is bookkeeping for the admin request log only.
func classifyOp(p Provider, pattern string, query url.Values, body []byte) string {
	method, path, ok := strings.Cut(pattern, " ")
	if !ok {
		return ""
	}
	switch {
	case strings.Contains(path, "/labels"):
		return OpLabels
	case hasAnySuffix(path, "/merge/task-status/{task}"):
		return OpMerge
	case hasAnySuffix(path, "/merge"):
		if method == "GET" {
			return OpGet
		}
		return OpMerge
	case hasAnySuffix(path, "/decline"):
		return OpClose
	case hasAnySuffix(path, "/activities"):
		return OpGet
	case hasAnySuffix(path, "/pulls", "/merge_requests", "/pullrequests", "/pullrequests/", "/pull-requests", "/pullRequests"):
		switch method {
		case "GET":
			// Azure DevOps lists active pull requests without a source branch to publish commit statuses
			// (scm-azuredevops.md); only a lookup by source branch is find open pull request.
			if p == AzureDevOps && query.Get("searchCriteria.sourceRefName") == "" {
				return ""
			}
			return OpFindOpen
		case "POST":
			return OpCreate
		}
		return ""
	case hasAnySuffix(path, "/pulls/{number}", "/pulls/{index}", "/merge_requests/{iid}", "/pullrequests/{id}",
		"/pull-requests/{id}", "/pullRequests/{id}"):
		if method == "GET" {
			return OpGet
		}
		return classifyPRWrite(p, body)
	}
	return ""
}

// classifyPRWrite names the operation of a write to a pull request resource.
func classifyPRWrite(p Provider, body []byte) string {
	var fields map[string]any
	_ = json.Unmarshal(body, &fields)
	str := func(key string) string {
		v, _ := fields[key].(string)
		return strings.ToLower(v)
	}
	switch p {
	case GitHub, Gitea, Forgejo:
		if str("state") == "closed" {
			return OpClose
		}
	case GitLab:
		if str("state_event") == "close" {
			return OpClose
		}
		if _, add := fields["add_labels"]; add {
			return OpLabels
		}
		if _, remove := fields["remove_labels"]; remove {
			return OpLabels
		}
	case AzureDevOps:
		switch str("status") {
		case "abandoned":
			return OpClose
		case "completed":
			return OpMerge
		}
	default:
	}
	return OpUpdate
}

func hasAnySuffix(s string, suffixes ...string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(s, suffix) {
			return true
		}
	}
	return false
}
