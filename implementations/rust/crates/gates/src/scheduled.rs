//! ScheduledCommitStatus controller (scheduled-commit-status.md).

use crate::common::{self, ChildSpec, SCHEDULED};
use crate::cron::{self, Schedule};
use async_trait::async_trait;
use chrono::{DateTime, Duration as CDuration, Utc};
use chrono_tz::Tz;
use kube::Resource;
use promoter_core::config::Section;
use promoter_core::duration::{format_go_duration, parse_go_duration};
use promoter_core::k8s;
use promoter_core::names::go_quote;
use promoter_core::status;
use promoter_core::types::*;
use promoter_core::{Context, ControllerId, Error, ObjectKey, Outcome, Reconciler};
use std::collections::BTreeSet;
use std::sync::Arc;
use std::time::Duration;

const ID: ControllerId = ControllerId::ScheduledCommitStatus;

/// Registers the controller and the watches that trigger it.
pub fn register(ctx: &Arc<Context>) {
    ctx.add_controller(ID, Arc::new(ScheduledCommitStatusReconciler));
    // SCS-30
    common::watch_own::<ScheduledCommitStatus>(ctx, ID, |c| &c.cache.scheduled_commit_statuses);
    // SCS-31
    common::watch_promotion_strategies::<ScheduledCommitStatus>(
        ctx,
        ID,
        |c| &c.cache.scheduled_commit_statuses,
        |g| g.spec.promotion_strategy_ref.name.as_str(),
        |o, n| match (o, n) {
            (Some(o), Some(n)) => {
                common::generation_changed(o, n) || common::env_status_changed(o, n, |e| e.proposed.hydrated.clone())
            }
            _ => true,
        },
    );
}

pub struct ScheduledCommitStatusReconciler;

#[async_trait]
impl Reconciler for ScheduledCommitStatusReconciler {
    async fn reconcile(&self, ctx: Arc<Context>, key: ObjectKey) -> Outcome {
        // SCS-1
        let Some(obj) = k8s::get_visible::<ScheduledCommitStatus>(&ctx, &key.namespace, &key.name).await? else {
            return Ok(None);
        };
        let now = promoter_core::time::now();
        let mut st = obj.status.clone();
        let mut children = Vec::new();
        let mut earliest: Option<DateTime<Utc>> = None;
        let res = evaluate(&ctx, &obj, now, &mut st, &mut children, &mut earliest).await;
        status::finish(&ctx, &obj, &st, &res, common::readiness(&children)).await?;
        // SCS-32
        if let Some(t) = earliest {
            let n = promoter_core::time::now();
            let d = (t - n).to_std().unwrap_or(Duration::ZERO) + Duration::from_secs(1);
            return Ok(Some(d));
        }
        Ok(common::requeue(ctx.requeue_duration(Section::ScheduledCommitStatus).unwrap_or(Duration::from_secs(3600))))
    }
}

async fn evaluate(
    ctx: &Arc<Context>,
    s: &ScheduledCommitStatus,
    now: DateTime<Utc>,
    st: &mut ScheduledCommitStatusStatus,
    children: &mut Vec<CommitStatus>,
    earliest: &mut Option<DateTime<Utc>>,
) -> Result<(), Error> {
    // SCS-2
    ctx.check_instance_id()?;
    let ns = k8s::namespace_of(s.meta());
    // SCS-3
    let ps = common::get_ps(ctx, ns, &s.spec.promotion_strategy_ref.name)?;
    // SCS-4
    let missing: Vec<&str> = s
        .spec
        .environments
        .iter()
        .filter(|e| !ps.spec.environments.iter().any(|p| p.branch == e.branch))
        .map(|e| e.branch.as_str())
        .collect();
    if !missing.is_empty() {
        return Err(Error::new(format!(
            "branches not found in PromotionStrategy {}: {}",
            go_quote(k8s::name_of(ps.meta())),
            missing.join(", ")
        )));
    }
    // SCS-5
    let prev = s.status.environments.clone();
    let mut envs = Vec::new();
    let mut keep = BTreeSet::new();
    for e in &s.spec.environments {
        let b = &e.branch;
        let Some(pe) = common::ps_env(&ps, b) else { continue };
        let sha = pe.proposed.hydrated.sha.clone();
        if sha.is_empty() {
            continue;
        }
        let allow: Vec<ScheduleWindow> = s.spec.allow.iter().chain(e.allow.iter()).cloned().collect();
        let exclude: Vec<ScheduleWindow> = s.spec.exclude.iter().chain(e.exclude.iter()).cloned().collect();
        let r = match evaluate_windows(&allow, &exclude, &s.spec.timezone, now) {
            Ok(r) => r,
            Err(err) => {
                st.environments = envs;
                return Err(Error::new(format!("failed to evaluate windows for environment {}: {err}", go_quote(b))));
            }
        };
        for t in [r.active.as_ref(), r.next.as_ref()].into_iter().flatten() {
            if earliest.map(|x| t.time < x).unwrap_or(true) {
                *earliest = Some(t.time);
            }
        }
        let spec = ChildSpec {
            branch: b.clone(),
            key: s.spec.key.clone(),
            name: format!("{}/{b}", s.spec.key),
            sha: sha.clone(),
            phase: r.phase.to_string(),
            description: r.message.clone(),
            url: String::new(),
            repo: ps.spec.git_repository_ref.name.clone(),
            publish_to: s.spec.publish_to.clone(),
        };
        let cs = match common::write_child(ctx, &SCHEDULED, s, &spec).await {
            Ok(cs) => cs,
            Err(err) => {
                st.environments = envs;
                return Err(err);
            }
        };
        envs.push(ScheduledEnvironmentStatus {
            branch: b.clone(),
            sha,
            phase: r.phase.to_string(),
            active: r.active.as_ref().map(|t| t.to_ref()),
            next: r.next.as_ref().map(|t| t.to_ref()),
        });
        keep.insert(k8s::name_of(cs.meta()).to_string());
        children.push(cs);
        let old = prev.iter().find(|x| &x.branch == b).map(|x| x.phase.as_str());
        common::phase_event(ctx, s, &s.spec.key, b, old, r.phase).await;
    }
    st.environments = envs;
    // SCS-6
    common::delete_orphans(ctx, &SCHEDULED, s, &keep, &common::no_legacy).await?;
    Ok(())
}

/// A window after validation.
struct Win {
    cron: String,
    sched: Schedule,
    tz: Tz,
    dur: CDuration,
}

impl Win {
    fn tz(&self) -> &Tz {
        self.sched.tz.as_ref().unwrap_or(&self.tz)
    }
    /// The start of the window if it is open at `now`.
    fn open_start(&self, now: DateTime<Utc>) -> Option<DateTime<Utc>> {
        self.sched.latest_in(self.tz(), now - self.dur, now)
    }
    fn next_fire(&self, now: DateTime<Utc>) -> Option<DateTime<Utc>> {
        self.sched.next(self.tz(), now)
    }
}

#[derive(Clone, Debug, PartialEq)]
pub struct Transition {
    pub time: DateTime<Utc>,
    pub allow: String,
    pub exclude: String,
}

impl Transition {
    fn to_ref(&self) -> WindowRef {
        WindowRef {
            allow: self.allow.clone(),
            exclude: self.exclude.clone(),
            transition: Some(promoter_core::time::format_k8s(self.time)),
        }
    }
}

#[derive(Debug)]
pub struct WindowResult {
    pub phase: &'static str,
    pub message: String,
    pub active: Option<Transition>,
    pub next: Option<Transition>,
}

fn validate(w: &ScheduleWindow, what: &str, default_zone: &str) -> Result<Win, String> {
    let ns = parse_go_duration(&w.duration).map_err(|e| {
        format!("invalid {what} duration {} for cron {}: {e}", go_quote(&w.duration), go_quote(&w.cron))
    })?;
    if ns <= 0 {
        return Err(format!("{what} cron {} has non-positive duration {}", go_quote(&w.cron), format_go_duration(ns)));
    }
    let sched = cron::parse(&w.cron).map_err(|e| format!("invalid {what} cron {}: {e}", go_quote(&w.cron)))?;
    let zone = if w.timezone.is_empty() { default_zone } else { w.timezone.as_str() };
    let tz = cron::parse_zone(zone)
        .map_err(|e| format!("invalid timezone {} for {what} cron {}: {e}", go_quote(zone), go_quote(&w.cron)))?;
    Ok(Win { cron: w.cron.clone(), sched, tz, dur: CDuration::nanoseconds(ns) })
}

fn earliest(c: &[Transition]) -> Option<Transition> {
    let mut best: Option<&Transition> = None;
    for t in c {
        if best.map(|b| t.time < b.time).unwrap_or(true) {
            best = Some(t);
        }
    }
    best.cloned()
}

/// SCS-10: window evaluation.
pub fn evaluate_windows(
    allow: &[ScheduleWindow],
    exclude: &[ScheduleWindow],
    zone: &str,
    now: DateTime<Utc>,
) -> Result<WindowResult, String> {
    let mut ex = Vec::new();
    for w in exclude {
        ex.push(validate(w, "exclude", zone)?);
    }
    let mut al = Vec::new();
    for w in allow {
        al.push(validate(w, "allow", zone)?);
    }
    let mut candidates: Vec<Transition> = Vec::new();
    // 1. exclusions
    let mut open_ex: Option<(&Win, DateTime<Utc>)> = None;
    for x in &ex {
        if let Some(start) = x.open_start(now) {
            let end = start + x.dur;
            if open_ex.map(|(_, e)| end > e).unwrap_or(true) {
                open_ex = Some((x, end));
            }
        } else if let Some(nf) = x.next_fire(now) {
            candidates.push(Transition { time: nf, allow: String::new(), exclude: x.cron.clone() });
        }
    }
    // 2.
    if let Some((x, end)) = open_ex {
        let t = Transition { time: end, allow: String::new(), exclude: x.cron.clone() };
        return Ok(WindowResult {
            phase: "pending",
            message: format!("Promotion blocked by exclusion window (cron: {})", x.cron),
            active: Some(t.clone()),
            next: Some(t),
        });
    }
    // 3.
    if al.is_empty() {
        return Ok(WindowResult {
            phase: "success",
            message: "Promotion allowed (no active exclusion)".into(),
            active: None,
            next: earliest(&candidates),
        });
    }
    // 4.
    let mut open_al: Option<(&Win, DateTime<Utc>)> = None;
    let mut nearest: Option<(&Win, DateTime<Utc>)> = None;
    for a in &al {
        if let Some(start) = a.open_start(now) {
            let end = start + a.dur;
            if open_al.map(|(_, e)| end > e).unwrap_or(true) {
                open_al = Some((a, end));
            }
            candidates.push(Transition { time: end, allow: a.cron.clone(), exclude: String::new() });
        } else if let Some(nf) = a.next_fire(now) {
            if nearest.map(|(_, t)| nf < t).unwrap_or(true) {
                nearest = Some((a, nf));
            }
        }
    }
    // 5.
    if let Some((a, end)) = open_al {
        return Ok(WindowResult {
            phase: "success",
            message: format!("Promotion allowed (inside window: cron {})", a.cron),
            active: Some(Transition { time: end, allow: a.cron.clone(), exclude: String::new() }),
            next: earliest(&candidates),
        });
    }
    // 6.
    if let Some((a, t)) = nearest {
        candidates.push(Transition { time: t, allow: a.cron.clone(), exclude: String::new() });
    }
    Ok(WindowResult {
        phase: "pending",
        message: "Promotion blocked (outside all allow windows)".into(),
        active: None,
        next: earliest(&candidates),
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    fn t(s: &str) -> DateTime<Utc> {
        DateTime::parse_from_rfc3339(s).unwrap().with_timezone(&Utc)
    }
    fn w(cron: &str, d: &str) -> ScheduleWindow {
        ScheduleWindow { cron: cron.into(), duration: d.into(), ..Default::default() }
    }

    #[test]
    fn examples() {
        let now = t("2026-01-03T10:00:30Z"); // Saturday
        let r = evaluate_windows(&[w("* * * * *", "24h")], &[], "", now).unwrap();
        assert_eq!(r.phase, "success");
        assert_eq!(r.active.unwrap().time, t("2026-01-04T10:00:00Z"));
        let r = evaluate_windows(&[], &[w("0 0 29 2 *", "1h")], "UTC", now).unwrap();
        assert_eq!(r.phase, "success");
        assert_eq!(r.message, "Promotion allowed (no active exclusion)");
        assert_eq!(r.next.unwrap().time, t("2028-02-29T00:00:00Z"));
        let r = evaluate_windows(&[w("* * * * *", "24h")], &[w("* * * * *", "1h")], "UTC", now).unwrap();
        assert_eq!(r.phase, "pending");
        assert_eq!(r.active.as_ref().unwrap().exclude, "* * * * *");
        let r = evaluate_windows(&[w("0 9 * * 1-5", "8h")], &[], "UTC", now).unwrap();
        assert_eq!(r.phase, "pending");
        assert_eq!(r.message, "Promotion blocked (outside all allow windows)");
        let n = r.next.unwrap();
        assert_eq!(n.allow, "0 9 * * 1-5");
        assert_eq!(n.time, t("2026-01-05T09:00:00Z"));
    }

    #[test]
    fn errors() {
        let now = t("2026-01-03T10:00:30Z");
        assert_eq!(
            evaluate_windows(&[], &[w("* * * * *", "0s")], "", now).unwrap_err(),
            "exclude cron \"* * * * *\" has non-positive duration 0s"
        );
        assert!(evaluate_windows(&[w("bad", "1h")], &[], "", now)
            .unwrap_err()
            .starts_with("invalid allow cron \"bad\": "));
        let mut x = w("* * * * *", "1h");
        x.timezone = "Mars/Base".into();
        assert!(evaluate_windows(&[x], &[], "", now)
            .unwrap_err()
            .starts_with("invalid timezone \"Mars/Base\" for allow cron \"* * * * *\": "));
    }
}
