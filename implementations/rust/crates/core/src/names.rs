//! Names, labels and quoting (common.md C-50, C-51, C-52, C-62).

/// Label key prefix and keys (C-52).
pub const LABEL_INSTANCE_ID: &str = "promoter.argoproj.io/instance-id";
pub const LABEL_PROMOTION_STRATEGY: &str = "promoter.argoproj.io/promotion-strategy";
pub const LABEL_CHANGE_TRANSFER_POLICY: &str = "promoter.argoproj.io/change-transfer-policy";
pub const LABEL_ENVIRONMENT: &str = "promoter.argoproj.io/environment";
pub const LABEL_COMMIT_STATUS: &str = "promoter.argoproj.io/commit-status";
pub const LABEL_WRCS_ACCESS: &str = "promoter.argoproj.io/webrequestcommitstatus-access";
pub const LABEL_KUBECONFIG: &str = "sigs.k8s.io/multicluster-runtime-kubeconfig";

/// Finalizers (C-54).
pub const FINALIZER_SCM_PROVIDER: &str = "scmprovider.promoter.argoproj.io/finalizer";
pub const FINALIZER_CLUSTER_SCM_PROVIDER: &str = "clusterscmprovider.promoter.argoproj.io/finalizer";
pub const FINALIZER_SCM_PROVIDER_SECRET: &str = "scmprovider.promoter.argoproj.io/secret-finalizer";
pub const FINALIZER_CLUSTER_SCM_PROVIDER_SECRET: &str = "clusterscmprovider.promoter.argoproj.io/secret-finalizer";
pub const FINALIZER_GIT_REPOSITORY: &str = "gitrepository.promoter.argoproj.io/finalizer";
pub const FINALIZER_PULL_REQUEST: &str = "pullrequest.promoter.argoproj.io/finalizer";
pub const FINALIZER_CTP: &str = "changetransferpolicy.promoter.argoproj.io/finalizer";
pub const FINALIZER_CTP_ON_PR: &str = "changetransferpolicy.promoter.argoproj.io/pullrequest-finalizer";
pub const FINALIZER_RAC: &str = "restoreactivecommit.promoter.argoproj.io/finalizer";

/// API group/version of every promoter resource.
pub const GROUP: &str = "promoter.argoproj.io";
pub const API_VERSION: &str = "promoter.argoproj.io/v1alpha1";

/// Name of the ControllerConfiguration (C-10).
pub const CC_NAME: &str = "promoter-controller-configuration";

/// 32-bit FNV-1a.
pub fn fnv1a32(bytes: &[u8]) -> u32 {
    let mut h: u32 = 2166136261;
    for b in bytes {
        h ^= *b as u32;
        h = h.wrapping_mul(16777619);
    }
    h
}

/// Replaces every maximal run of characters outside `[a-zA-Z0-9]` with one `-`.
pub fn collapse_non_alnum(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let mut in_run = false;
    for c in s.chars() {
        if c.is_ascii_alphanumeric() {
            out.push(c);
            in_run = false;
        } else if !in_run {
            out.push('-');
            in_run = true;
        }
    }
    out
}

/// Steps 3 to 6 of C-50 for a given (already collapsed and lower-cased) stem and hash string.
pub fn safe_name_from_parts(stem: &str, hash: &str) -> String {
    let budget = 253usize.saturating_sub(hash.len() + 1);
    let mut stem = stem.trim_matches('-').to_string();
    if stem.is_empty() {
        stem = "x".into();
    }
    if stem.len() > budget {
        stem.truncate(budget);
    }
    let mut stem = stem.trim_end_matches('-').to_string();
    if stem.is_empty() {
        stem = "x".into();
    }
    format!("{stem}-{hash}")
}

/// `SafeName(s)` (C-50).
pub fn safe_name(s: &str) -> String {
    let stem = collapse_non_alnum(s).to_lowercase();
    let hash = format!("{:x}", fnv1a32(stem.as_bytes()));
    safe_name_from_parts(&stem, &hash)
}

/// `SafeLabel(s)` (C-51).
pub fn safe_label(s: &str) -> String {
    let collapsed = collapse_non_alnum(s);
    let chars: Vec<char> = collapsed.chars().collect();
    let kept: String = if chars.len() > 63 { chars[chars.len() - 63..].iter().collect() } else { collapsed };
    kept.trim_matches('-').to_string()
}

/// Go-quoted string (C-62), like Go's `strconv.Quote`.
pub fn go_quote(s: &str) -> String {
    let mut out = String::with_capacity(s.len() + 2);
    out.push('"');
    for c in s.chars() {
        match c {
            '"' => out.push_str("\\\""),
            '\\' => out.push_str("\\\\"),
            '\u{7}' => out.push_str("\\a"),
            '\u{8}' => out.push_str("\\b"),
            '\t' => out.push_str("\\t"),
            '\n' => out.push_str("\\n"),
            '\u{b}' => out.push_str("\\v"),
            '\u{c}' => out.push_str("\\f"),
            '\r' => out.push_str("\\r"),
            c if is_go_printable(c) => out.push(c),
            c if (c as u32) < 0x80 => out.push_str(&format!("\\x{:02x}", c as u32)),
            c if (c as u32) < 0x10000 => out.push_str(&format!("\\u{:04x}", c as u32)),
            c => out.push_str(&format!("\\U{:08x}", c as u32)),
        }
    }
    out.push('"');
    out
}

fn is_go_printable(c: char) -> bool {
    let u = c as u32;
    if u < 0x20 || u == 0x7f {
        return false;
    }
    if (0x80..0xa0).contains(&u) {
        return false;
    }
    // Rough approximation of unicode.IsPrint: exclude format/separator controls commonly unprintable.
    !matches!(u, 0xad | 0x2028 | 0x2029 | 0xfeff | 0xfff9..=0xfffb)
        && !(0xe000..=0xf8ff).contains(&u)
        && !(0xd800..=0xdfff).contains(&u)
}

/// Cleans a slash-separated path like Go's `path.Clean`, but returns "" for an empty input.
/// Collapses repeated `/`, drops `.` segments, resolves `..` and drops a trailing `/`.
pub fn clean_path(p: &str) -> String {
    if p.is_empty() {
        return String::new();
    }
    let rooted = p.starts_with('/');
    let mut parts: Vec<&str> = Vec::new();
    for seg in p.split('/') {
        match seg {
            "" | "." => {}
            ".." => {
                if !parts.is_empty() && *parts.last().unwrap() != ".." {
                    parts.pop();
                } else if !rooted {
                    parts.push("..");
                }
            }
            s => parts.push(s),
        }
    }
    let joined = parts.join("/");
    if rooted {
        format!("/{joined}")
    } else if joined.is_empty() {
        ".".into()
    } else {
        joined
    }
}

/// Joins path elements with `/` and cleans the result (Go's `path.Join`).
pub fn join_path(elems: &[&str]) -> String {
    let non_empty: Vec<&str> = elems.iter().copied().filter(|e| !e.is_empty()).collect();
    if non_empty.is_empty() {
        return String::new();
    }
    clean_path(&non_empty.join("/"))
}

/// The CTP name for (PromotionStrategy, branch): `SafeName(ps + "-" + branch)` (PS-20).
pub fn ctp_name(ps_name: &str, branch: &str) -> String {
    safe_name(&format!("{ps_name}-{branch}"))
}

/// History name of a CTP (CTP-15): last 245 characters, strip leading `-` (or `x`), then `-history`.
pub fn ctph_name(ctp_name: &str) -> String {
    let chars: Vec<char> = ctp_name.chars().collect();
    let tail: String =
        if chars.len() > 245 { chars[chars.len() - 245..].iter().collect() } else { ctp_name.to_string() };
    let mut t = tail.trim_start_matches('-').to_string();
    if t.is_empty() {
        t = "x".into();
    }
    format!("{t}-history")
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn safe_name_examples() {
        assert_eq!(safe_name("a"), "a-e40c292c");
        assert_eq!(safe_name("my-tcs-environment/development-timed"), "my-tcs-environment-development-timed-5e50204a");
        assert_eq!(safe_name("--Hello World!!"), "hello-world-d01d498");
        let long = format!("{}/x", "abcdefghij".repeat(30));
        let n = safe_name(&long);
        assert_eq!(n.len(), 253);
        assert!(n.ends_with("-e355a22c"));
    }
    #[test]
    fn safe_label_examples() {
        assert_eq!(safe_label("environment/development"), "environment-development");
        assert_eq!(safe_label("--Hello World!!"), "Hello-World");
        let s = format!("prefix/{}/env", "abcdefghij".repeat(7));
        assert_eq!(safe_label(&s), format!("bcdefghij{}-env", "abcdefghij".repeat(5)));
        assert_eq!(safe_label(""), "");
    }
    #[test]
    fn clean() {
        assert_eq!(join_path(&["environment/dev-next", "apps/demo/"]), "environment/dev-next/apps/demo");
        assert_eq!(join_path(&["a//b", "./c/../d"]), "a/b/d");
    }
    #[test]
    fn quote() {
        assert_eq!(go_quote("a\"b\\c\n"), "\"a\\\"b\\\\c\\n\"");
        assert_eq!(go_quote("é"), "\"é\"");
    }
}
