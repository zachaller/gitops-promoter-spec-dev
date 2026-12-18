package core

import (
	"fmt"
	"hash/fnv"
	"strconv"
	"strings"
)

// Label keys (C-52).
const (
	LabelPrefix               = "promoter.argoproj.io/"
	LabelInstanceID           = "promoter.argoproj.io/instance-id"
	LabelPromotionStrategy    = "promoter.argoproj.io/promotion-strategy"
	LabelChangeTransferPolicy = "promoter.argoproj.io/change-transfer-policy"
	LabelEnvironment          = "promoter.argoproj.io/environment"
	LabelCommitStatus         = "promoter.argoproj.io/commit-status"
	LabelWebRequestAccess     = "promoter.argoproj.io/webrequestcommitstatus-access"
)

// Finalizers (C-54).
const (
	FinalizerScmProvider              = "scmprovider.promoter.argoproj.io/finalizer"
	FinalizerClusterScmProvider       = "clusterscmprovider.promoter.argoproj.io/finalizer"
	FinalizerScmProviderSecret        = "scmprovider.promoter.argoproj.io/secret-finalizer"
	FinalizerClusterScmProviderSecret = "clusterscmprovider.promoter.argoproj.io/secret-finalizer"
	FinalizerGitRepository            = "gitrepository.promoter.argoproj.io/finalizer"
	FinalizerPullRequest              = "pullrequest.promoter.argoproj.io/finalizer"
	FinalizerChangeTransferPolicy     = "changetransferpolicy.promoter.argoproj.io/finalizer"
	FinalizerCTPOnPullRequest         = "changetransferpolicy.promoter.argoproj.io/pullrequest-finalizer"
	FinalizerRestoreActiveCommit      = "restoreactivecommit.promoter.argoproj.io/finalizer"
)

// FieldManager returns `promoter.argoproj.io/<lower-case kind>-controller` (C-56, GATE-6).
func FieldManager(kind string) string {
	return "promoter.argoproj.io/" + strings.ToLower(kind) + "-controller"
}

func isAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

// sanitizeRuns replaces every maximal run of characters outside [a-zA-Z0-9] with one '-'.
// Non-ASCII runes are outside the class.
func sanitizeRuns(s string) string {
	var b strings.Builder
	inRun := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if isAlnum(c) {
			b.WriteByte(c)
			inRun = false
			continue
		}
		if !inRun {
			b.WriteByte('-')
			inRun = true
		}
	}
	return b.String()
}

// FNV32aHex is the 32-bit FNV-1a hash of s in lower-case hex without leading zeros.
func FNV32aHex(s string) string {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return strconv.FormatUint(uint64(h.Sum32()), 16)
}

// SafeNameWithHash applies steps 3 to 6 of rule C-50 to an already sanitized, lower-cased stem and a hash.
func SafeNameWithHash(stem, hash string) string {
	budget := 253 - len(hash) - 1
	stem = strings.Trim(stem, "-")
	if stem == "" {
		stem = "x"
	}
	if len(stem) > budget {
		stem = stem[:budget]
	}
	stem = strings.TrimRight(stem, "-")
	if stem == "" {
		stem = "x"
	}
	return stem + "-" + hash
}

// SafeName implements rule C-50.
func SafeName(s string) string {
	stem := strings.ToLower(sanitizeRuns(s))
	return SafeNameWithHash(stem, FNV32aHex(stem))
}

// SafeLabel implements rule C-51.
func SafeLabel(s string) string {
	v := sanitizeRuns(s)
	if len(v) > 63 {
		v = v[len(v)-63:]
	}
	return strings.Trim(v, "-")
}

// CTPName is the ChangeTransferPolicy name for (PromotionStrategy, branch) (PS-20).
func CTPName(psName, branch string) string {
	return SafeName(psName + "-" + branch)
}

// HistoryName is the ChangeTransferPolicyHistory name of a CTP name (CTP-15).
func HistoryName(ctpName string) string {
	n := ctpName
	if len(n) > 245 {
		n = n[len(n)-245:]
	}
	n = strings.TrimLeft(n, "-")
	if n == "" {
		n = "x"
	}
	return n + "-history"
}

// GateChildName is the CommitStatus name of a gate child (GATE-2).
func GateChildName(parentName, branch, stem string) string {
	return SafeName(parentName + "-" + branch + "-" + stem)
}

// Quote writes s as a Go/JSON-like double-quoted string literal (C-62).
func Quote(s string) string { return strconv.Quote(s) }

// Truncate7 etc. helpers.
func ShortSHA(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

var _ = fmt.Sprintf
