use super::*;
use crate::value::{object_from_json, Value};
use serde_json::json;
use std::collections::BTreeMap;

fn r(t: &str, data: &Value) -> String {
    render("t", t, data, &[]).unwrap_or_else(|e| format!("ERR {}", e.message))
}

fn m(pairs: &[(&str, Value)]) -> Value {
    Value::map(pairs.iter().map(|(k, v)| (k.to_string(), v.clone())).collect())
}

#[test]
fn basics() {
    let d = m(&[("A", "x".into()), ("N", Value::Int(3)), ("L", Value::list(vec!["a".into(), "b".into()]))]);
    assert_eq!(r("hi {{ .A }}!", &d), "hi x!");
    assert_eq!(r("{{ .Missing }}", &d), "<no value>");
    assert_eq!(r("{{ .Missing.Deeper }}", &d), "<no value>");
    assert_eq!(r("a  {{- .A -}}  b", &d), "axb");
    assert_eq!(r("{{/* c */}}x", &d), "x");
    assert_eq!(r("{{ if eq .A \"x\" }}yes{{ else if eq .A \"y\" }}y{{ else }}no{{ end }}", &d), "yes");
    assert_eq!(r("{{ range $i, $v := .L }}{{ $i }}={{ $v }};{{ end }}", &d), "0=a;1=b;");
    assert_eq!(r("{{ range .Nope }}x{{ else }}empty{{ end }}", &d), "empty");
    assert_eq!(r("{{ $x := 1 }}{{ if true }}{{ $x = 2 }}{{ end }}{{ $x }}", &d), "2");
    assert_eq!(r("{{ .L }}", &d), "[a b]");
    assert_eq!(r("{{ printf \"%s-%d-%q\" .A .N .A }}", &d), "x-3-\"x\"");
    assert_eq!(r("{{ \"abcdef\" | trunc 3 }}", &d), "abc");
    assert_eq!(r("{{ trunc -2 \"abcdef\" }}", &d), "ef");
    assert_eq!(r("{{ urlQueryEscape \"a b/c\" }}", &d), "a+b%2Fc");
    assert_eq!(r("{{ index .L 1 }}", &d), "b");
    assert!(r("{{ index .L 5 }}", &d).starts_with("ERR failed to execute template:"));
    assert!(r("{{ .A", &d).starts_with("ERR failed to parse template:"));
    assert_eq!(r("{{ and 1 0 }} {{ or 0 \"\" 5 }} {{ not .A }}", &d), "0 5 false");
    assert_eq!(r("{{ len .L }} {{ toJson .L }} {{ quote .A 1 }}", &d), "2 [\"a\",\"b\"] \"x\" \"1\"");
    assert_eq!(r("{{ dict \"a\" 1 \"b\" \"c\" }}", &d), "map[a:1 b:c]");
    assert_eq!(r("{{ default \"d\" .Missing }}|{{ default \"d\" .A }}", &d), "d|x");
    assert!(r("{{ eq .N \"x\" }}", &d).starts_with("ERR"));
    assert_eq!(r("{{ eq .Missing \"x\" }}", &d), "false");
    assert_eq!(r("{{ $.A }}{{ with .L }}{{ $.A }}{{ end }}", &d), "xx");
    assert_eq!(r("{{ replace \"|\" \"\\\\|\" \"a|b\" }}", &d), "a\\|b");
    assert!(r("{{ nosuchfunc 1 }}", &d).starts_with("ERR failed to parse template"));
}

#[test]
fn missingkey_options() {
    let sm = Value::string_map(&BTreeMap::from([("k".to_string(), "v".to_string())]));
    let d = m(&[("M", sm)]);
    assert_eq!(render("t", "[{{ .M.x }}]", &d, &["missingkey=zero".into()]).unwrap(), "[]");
    assert_eq!(render("t", "[{{ .M.x }}]", &d, &[]).unwrap(), "[<no value>]");
    assert!(render("t", "[{{ .M.x }}]", &d, &["missingkey=error".into()]).is_err());
    assert!(render("t", "x", &d, &["bogus".into()]).is_err());
    assert_eq!(render("t", "{{ range $k, $v := .M }}{{ $k }}={{ $v }}{{ end }}", &d, &[]).unwrap(), "k=v");
    assert_eq!(render("t", "{{ index .M \"k\" }}{{ index .M \"zz\" }}", &d, &[]).unwrap(), "v");
}

fn ctp_data(with_ps: bool) -> Value {
    let ctp = json!({
        "metadata": {"name": "c"},
        "spec": {"activeBranch": "environment/development", "activePath": "apps/demo", "proposedBranch": "environment/development-next"},
        "status": {
            "active": {"dry": {"sha": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "repoURL": "https://h/o/r", "subject": "old|x"}},
            "proposed": {"dry": {"sha": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "subject": "new",
                "references": [{"commit": {"sha": "cccccccccc", "repoURL": "https://h/o/code", "subject": "code change"}}]}}
        }
    });
    let ps = json!({"metadata": {"name": "my-ps"}, "status": {"environments": [
        {"branch": "environment/development", "active": {"dry": {"sha": "aaaaaaaaaa"}}, "proposed": {"dry": {"sha": "bbbbbbbbbb"}}, "pullRequest": {"id": "7", "url": "https://pr/7"}},
        {"branch": "environment/staging", "active": {"dry": {"sha": "dddddddddd"}}, "proposed": {"dry": {"sha": ""}}}
    ]}});
    m(&[
        ("ChangeTransferPolicy", object_from_json("ChangeTransferPolicy", Some(&ctp))),
        ("PromotionStrategy", object_from_json("PromotionStrategy", if with_ps { Some(&ps) } else { None })),
    ])
}

#[test]
fn default_templates() {
    let t: BTreeMap<String, String> = serde_json::from_str(include_str!("testdata_default_templates.json")).unwrap();
    let d = ctp_data(true);
    let title = r(&t["title"], &d);
    assert_eq!(title, "Promote `apps/demo` (bbbbb) to `environment/development`");
    let desc = r(&t["description"], &d);
    assert!(
        desc.contains("This PR promotes changes to **`environment/development`** (PromotionStrategy `my-ps`)"),
        "{desc}"
    );
    assert!(
        desc.contains("| `environment/development` **(this PR)** | aaaaaaa | bbbbbbb | [#7](https://pr/7) |"),
        "{desc}"
    );
    assert!(desc.contains("| `environment/staging` | ddddddd |  | — |"), "{desc}");
    assert!(desc.contains("old\\|x"), "{desc}");
    assert!(desc.contains("**Proposed:** [ccccccc](https://h/o/code/commit/cccccccccc) — code change"), "{desc}");
    let msg = r(&t["commitMessage"], &d);
    assert!(msg.starts_with("Promote apps/demo (bbbbb) to environment/development\n"), "{msg}");
    let d2 = ctp_data(false);
    let desc2 = r(&t["description"], &d2);
    assert!(desc2.contains("This PR promotes changes to **`environment/development`**."), "{desc2}");
    assert!(r("{{ .PromotionStrategy.Name }}", &d2).starts_with("ERR failed to execute template"));
    assert!(r("{{ .ChangeTransferPolicy.Spec.NoSuchField }}", &d2).starts_with("ERR failed to execute template"));
}
