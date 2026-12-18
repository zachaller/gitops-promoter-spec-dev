use super::*;
use crate::value::{object_from_json, Field, ObjType, Type, Value};
use serde_json::json;
use std::collections::BTreeMap;

fn ev(src: &str, env: &Env) -> String {
    match eval(src, env) {
        Ok(v) => v.print(),
        Err(e) => format!("ERR {}", e.message),
    }
}

fn wrcs_env() -> Env {
    let body = json!({"approved": true, "validUntilUnix": 9999999999.0, "list": [1, 2, 3]});
    let mut resp = BTreeMap::new();
    resp.insert("StatusCode".to_string(), Value::Int(200));
    resp.insert("Body".to_string(), crate::value::from_json(&body));
    let ps = json!({"metadata": {"name": "ps"}, "status": {"environments": [
        {"branch": "env/dev", "proposed": {"hydrated": {"sha": "abc"}}},
        {"branch": "env/prod", "proposed": {"hydrated": {"sha": "def"}}}]}});
    Env::new()
        .with("Branch", "env/prod".into())
        .with("Phase", "pending".into())
        .with("Response", Value::map(resp))
        .with("PromotionStrategy", object_from_json("PromotionStrategy", Some(&ps)))
        .with("TriggerOutput", crate::value::from_json(&json!({"trackedSha": "def"})))
}

#[test]
fn syntax_and_semantics() {
    let env = wrcs_env();
    assert_eq!(ev("1 + 2 * 3", &env), "7");
    assert_eq!(ev("7 / 2", &env), "3.5");
    assert_eq!(ev("42 == 42.0", &env), "true");
    assert_eq!(ev("1_000 + 0x1F", &env), "1031");
    assert_eq!(ev("'a' + \"b\" + `c`", &env), "abc");
    assert_eq!(ev("\"x\" == 1", &env), "false");
    assert!(ev("\"x\" + 1", &env).starts_with("ERR"));
    assert!(ev("\"x\" < 1", &env).starts_with("ERR"));
    assert_eq!(ev("!true && false", &env), "false");
    assert_eq!(ev("not false", &env), "true");
    assert_eq!(ev("let x = 2; let y = 3; x * y", &env), "6");
    assert_eq!(ev("nil ?? 5", &env), "5");
    assert_eq!(ev("Missing ?? 'd'", &env), "d");
    assert!(ev("Missing.X ?? 1", &env).starts_with("ERR cannot fetch X from <nil>"));
    assert_eq!(ev("Missing?.X ?? 1", &env), "1");
    assert_eq!(ev("[1, 2, 3][-1]", &env), "3");
    assert!(ev("[][0]", &env).starts_with("ERR"));
    assert_eq!(ev("'abcdef'[:3]", &env), "abc");
    assert_eq!(ev("[1,2,3,4][2:]", &env), "[3 4]");
    assert_eq!(ev("[1,2,3][:50]", &env), "[1 2 3]");
    assert_eq!(ev("{a: 1, \"b-c\": 2,\n}['b-c']", &env), "2");
    assert_eq!(ev("2 in [1, 2]", &env), "true");
    assert_eq!(ev("'a' in {a: 1}", &env), "true");
    assert_eq!(ev("'abc' matches '^a.c$'", &env), "true");
    assert_eq!(ev("'abc' startsWith 'ab' && 'abc' endsWith 'bc' && 'abc' contains 'b'", &env), "true");
    assert_eq!(ev("1..3", &env), "[1 2 3]");
    assert_eq!(ev("2 ** 3", &env), "8");
    assert_eq!(ev("len('héllo')", &env), "5");
    assert_eq!(ev("int('42') + 1", &env), "43");
    assert_eq!(ev("float('1.5')", &env), "1.5");
    assert_eq!(ev("string(42)", &env), "42");
    assert_eq!(ev("flatten([['a'], ['b', ['c']]])", &env), "[a b c]");
    assert_eq!(ev("map([1,2], {# * 2})", &env), "[2 4]");
    assert_eq!(ev("all([], {# > 0}) && !any([], {# > 0})", &env), "true");
    assert_eq!(ev("now().Unix() > 0", &env), "true");
    assert_eq!(ev("true ? 1 : 2", &env), "1");
    assert_eq!(ev("upper('a') + lower('B') + trim('  x ')", &env), "Abx");
    assert_eq!(ev("split('a,b', ',')", &env), "[a b]");
    assert_eq!(ev("join(['a','b'], '-')", &env), "a-b");
    assert_eq!(ev("count([1,2,3], # > 1)", &env), "2");
    assert_eq!(ev("filter([1,2,3], # > 1)", &env), "[2 3]");
    assert_eq!(ev("findIndex([1,2,3], # == 3)", &env), "2");
    assert_eq!(ev("sum([1,2,3])", &env), "6");
    assert_eq!(ev("toJSON({a: 1})", &env), "{\n  \"a\": 1\n}");
    assert_eq!(ev("fromJSON('{\"a\": [1]}').a[0]", &env), "1");
    assert_eq!(ev("duration('1h').Seconds()", &env), "3600");
    assert_eq!(ev("'a' | upper()", &env), "A");
    assert!(ev("nosuchfunc(1)", &env).starts_with("ERR"));
}

#[test]
fn suite_examples() {
    let env = wrcs_env();
    assert_eq!(
        ev(
            "Response != nil ? (Response.StatusCode == 200 && Response.Body.approved == true) : Phase == \"success\"",
            &env
        ),
        "true"
    );
    assert_eq!(
        ev("Response == nil ? { phase: Phase } : (Response.StatusCode >= 500 ? { phase: \"failure\" } : { phase: Response.StatusCode == 200 ? \"success\" : \"pending\" })", &env),
        "map[phase:success]"
    );
    assert_eq!(ev("find(PromotionStrategy.Status.Environments, {.Branch == Branch}).Proposed.Hydrated.Sha != (TriggerOutput[\"trackedSha\"] ?? \"\")", &env), "false");
    assert_eq!(ev("Response != nil ? (Response.StatusCode == 200 && float(now().Unix()) < Response.Body.validUntilUnix) : false", &env), "true");
    assert_eq!(ev("map(PromotionStrategy.Status.Environments, {let b = .Branch; let s = #.Proposed.Hydrated.Sha; b + '=' + s})", &env), "[env/dev=abc env/prod=def]");
    assert!(ev("PromotionStrategy.Status.NoSuch", &env).starts_with("ERR"));
}

#[test]
fn typed() {
    let commit = ObjType::new(
        "Commit",
        vec![
            Field::new("SHA", Type::Str),
            Field::new("Subject", Type::Str),
            Field::new("Body", Type::Str),
            Field::new("Author", Type::Str),
            Field::new("Trailers", Type::map(Type::list(Type::Str))),
        ],
    );
    let tenv = TypeEnv::new().with("Commit", Type::Object(commit.clone()));
    let c = |s: &str| compile(s, Some(&tenv), Some(&Type::Bool)).map(|_| ()).map_err(|e| e.message);
    assert!(c("Commit.Author != \"\"").is_ok());
    assert!(c("Commit.Subject startsWith \"feat:\"").is_ok());
    assert!(c("!(Commit.Subject startsWith \"Revert\")").is_ok());
    assert!(c("\"yes\" in Commit.Trailers[\"Approved\"]").is_ok());
    assert!(c("len(Commit.Trailers[\"Signed-off-by\"]) > 0").is_ok());
    assert!(c("Commit.Invalid").is_err());
    assert!(c("Commit.Invalid..Field").is_err());
    assert!(c("Other == 1").is_err());
    assert!(c("Commit.Subject").is_err());
    let mut tr = BTreeMap::new();
    tr.insert("Approved".to_string(), vec!["yes".to_string()]);
    let mut vals = BTreeMap::new();
    vals.insert("Trailers".to_string(), Value::string_list_map(&tr));
    let env = Env::new().with("Commit", Value::object(&commit, vals));
    let p = compile(
        "\"yes\" in Commit.Trailers[\"Approved\"] && len(Commit.Trailers[\"Nope\"]) == 0",
        Some(&tenv),
        Some(&Type::Bool),
    )
    .unwrap();
    assert_eq!(p.run(&env).unwrap().print(), "true");

    // CTP-L1 environment
    let ctp_t = crate::value::kind_type("ChangeTransferPolicy").unwrap();
    let ps_t = crate::value::kind_type("PromotionStrategy").unwrap();
    let spec_t = ctp_t.field("Spec").unwrap().ty.clone();
    let status_t = ctp_t.field("Status").unwrap().ty.clone();
    let tenv =
        TypeEnv::new().with("Spec", spec_t).with("Status", status_t).with("PromotionStrategy", Type::Object(ps_t));
    let c = |s: &str| compile(s, Some(&tenv), None).map(|_| ()).map_err(|e| e.message);
    assert!(c("len(Status.Proposed.CommitStatuses) > 0 && all(Status.Proposed.CommitStatuses, {.Phase == 'success'}) ? ['lgtm', 'approved'] : []").is_ok());
    assert!(c("flatten([['promoter'], map(Spec.ProposedCommitStatuses, {.Key})])").is_ok());
    assert!(c("PromotionStrategy.Name").is_ok());
    assert!(c("Status.Invalid..Field").is_err());
    assert!(c("map(Spec.ProposedCommitStatuses, {.Nope})").is_err());
    let ctp =
        object_from_json("ChangeTransferPolicy", Some(&json!({"spec": {"proposedCommitStatuses": [{"key": "a"}]}})));
    let crate::value::Value::Object(o) = &ctp else { panic!() };
    let env = Env::new()
        .with("Spec", o.get("Spec").unwrap().clone())
        .with("Status", o.get("Status").unwrap().clone())
        .with("PromotionStrategy", object_from_json("PromotionStrategy", None));
    let p = compile("flatten([['promoter'], map(Spec.ProposedCommitStatuses, {.Key})])", Some(&tenv), None).unwrap();
    assert_eq!(p.run(&env).unwrap().print(), "[promoter a]");
    let p = compile("Status.Proposed.CommitStatuses[0].Phase", Some(&tenv), None).unwrap();
    assert!(p.run(&env).is_err());
    let p = compile("PromotionStrategy.Name", Some(&tenv), None).unwrap();
    assert!(p.run(&env).is_err());
}
