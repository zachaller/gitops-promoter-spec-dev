//! Cron expressions of scheduled-commit-status.md (SCS-20 .. SCS-22): five fields, optional
//! `CRON_TZ=`/`TZ=` prefix, wall-clock matching in a time zone (DST gaps skipped, overlaps fire twice).

use chrono::{DateTime, Datelike, Duration as CDuration, NaiveDate, TimeZone, Timelike, Utc};
use chrono_tz::Tz;

#[derive(Clone, Debug)]
pub struct Schedule {
    minute: u64,
    hour: u64,
    dom: u64,
    month: u64,
    dow: u64,
    dom_star: bool,
    dow_star: bool,
    /// Zone from a `CRON_TZ=`/`TZ=` prefix (overrides the window's zone).
    pub tz: Option<Tz>,
}

struct Bounds {
    min: u32,
    max: u32,
    names: &'static [&'static str],
}

const MINUTES: Bounds = Bounds { min: 0, max: 59, names: &[] };
const HOURS: Bounds = Bounds { min: 0, max: 23, names: &[] };
const DOM: Bounds = Bounds { min: 1, max: 31, names: &[] };
const MONTHS: Bounds = Bounds {
    min: 1,
    max: 12,
    names: &["jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"],
};
const DOW: Bounds = Bounds { min: 0, max: 6, names: &["sun", "mon", "tue", "wed", "thu", "fri", "sat"] };

/// Parses a time zone name (IANA). Empty means UTC; `Local` is taken as UTC.
pub fn parse_zone(name: &str) -> Result<Tz, String> {
    if name.is_empty() || name == "UTC" || name == "Local" {
        return Ok(chrono_tz::UTC);
    }
    name.parse::<Tz>().map_err(|_| format!("unknown time zone {name}"))
}

/// SCS-20: parses a cron expression.
pub fn parse(spec: &str) -> Result<Schedule, String> {
    let mut rest = spec.trim();
    let mut tz = None;
    if rest.starts_with("CRON_TZ=") || rest.starts_with("TZ=") {
        let i = rest.find(char::is_whitespace).unwrap_or(rest.len());
        let eq = rest.find('=').unwrap();
        let zone = &rest[eq + 1..i];
        tz = Some(parse_zone(zone).map_err(|e| format!("provided bad location {zone}: {e}"))?);
        rest = rest[i..].trim();
    }
    if rest.starts_with('@') {
        return Err(format!("unrecognized descriptor: {rest}"));
    }
    let fields: Vec<&str> = rest.split_whitespace().collect();
    if fields.len() != 5 {
        return Err(format!("expected exactly 5 fields, found {}: [{}]", fields.len(), fields.join(" ")));
    }
    let (minute, _) = parse_field(fields[0], &MINUTES)?;
    let (hour, _) = parse_field(fields[1], &HOURS)?;
    let (dom, dom_star) = parse_field(fields[2], &DOM)?;
    let (month, _) = parse_field(fields[3], &MONTHS)?;
    let (dow, dow_star) = parse_field(fields[4], &DOW)?;
    Ok(Schedule { minute, hour, dom, month, dow, dom_star, dow_star, tz })
}

fn parse_value(s: &str, b: &Bounds) -> Result<u32, String> {
    let l = s.to_ascii_lowercase();
    if let Some(i) = b.names.iter().position(|n| *n == l) {
        return Ok(i as u32 + b.min);
    }
    s.parse::<u32>().map_err(|_| format!("failed to parse int from {s}"))
}

/// Returns the bit set and whether the field is unrestricted (SCS-21).
fn parse_field(field: &str, b: &Bounds) -> Result<(u64, bool), String> {
    let mut bits = 0u64;
    let mut star = false;
    for item in field.split(',') {
        let parts: Vec<&str> = item.split('/').collect();
        if parts.len() > 2 {
            return Err(format!("too many slashes: {item}"));
        }
        let range = parts[0];
        let (start, end, is_star);
        if range == "*" || range == "?" {
            start = b.min;
            end = b.max;
            is_star = true;
        } else {
            let lh: Vec<&str> = range.split('-').collect();
            if lh.len() > 2 {
                return Err(format!("too many hyphens: {item}"));
            }
            start = parse_value(lh[0], b)?;
            end = if lh.len() == 2 {
                parse_value(lh[1], b)?
            } else if parts.len() == 2 {
                b.max
            } else {
                start
            };
            is_star = false;
        }
        let step = if parts.len() == 2 {
            parts[1].parse::<u32>().map_err(|_| format!("failed to parse int from {}", parts[1]))?
        } else {
            1
        };
        if start < b.min {
            return Err(format!("beginning of range ({start}) below minimum ({}): {item}", b.min));
        }
        if end > b.max {
            return Err(format!("end of range ({end}) above maximum ({}): {item}", b.max));
        }
        if start > end {
            return Err(format!("beginning of range ({start}) beyond end of range ({end}): {item}"));
        }
        if step == 0 {
            return Err(format!("step of range should be a positive number: {item}"));
        }
        if is_star && step == 1 {
            star = true;
        }
        let mut v = start;
        while v <= end {
            bits |= 1u64 << v;
            v += step;
        }
    }
    Ok((bits, star))
}

fn has(bits: u64, v: u32) -> bool {
    bits & (1u64 << v) != 0
}

impl Schedule {
    fn day_matches(&self, d: NaiveDate) -> bool {
        let dom = has(self.dom, d.day());
        let dow = has(self.dow, d.weekday().num_days_from_sunday());
        if self.dom_star || self.dow_star {
            dom && dow
        } else {
            dom || dow
        }
    }

    /// Every fire instant on local date `d` in `tz`, sorted.
    fn fires_on(&self, tz: &Tz, d: NaiveDate) -> Vec<DateTime<Utc>> {
        let mut v = Vec::new();
        if !has(self.month, d.month()) || !self.day_matches(d) {
            return v;
        }
        for h in 0..24u32 {
            if !has(self.hour, h) {
                continue;
            }
            for m in 0..60u32 {
                if !has(self.minute, m) {
                    continue;
                }
                let naive = d.and_hms_opt(h, m, 0).unwrap();
                match tz.from_local_datetime(&naive) {
                    chrono::LocalResult::None => {}
                    chrono::LocalResult::Single(t) => v.push(t.with_timezone(&Utc)),
                    chrono::LocalResult::Ambiguous(a, b) => {
                        v.push(a.with_timezone(&Utc));
                        v.push(b.with_timezone(&Utc));
                    }
                }
            }
        }
        v.sort();
        v
    }

    /// SCS-21 `nextFire(t)`: the earliest fire strictly after `t` (whole seconds), within five years.
    pub fn next(&self, tz: &Tz, t: DateTime<Utc>) -> Option<DateTime<Utc>> {
        let start = t.with_nanosecond(0).unwrap() + CDuration::seconds(1);
        let limit = t + CDuration::days(5 * 366);
        let mut d = start.with_timezone(tz).date_naive().pred_opt()?;
        let last = limit.with_timezone(tz).date_naive().succ_opt()?;
        let mut best: Option<DateTime<Utc>> = None;
        let mut found_day: Option<NaiveDate> = None;
        while d <= last {
            if let Some(fd) = found_day {
                if d > fd.succ_opt()? {
                    break;
                }
            }
            for f in self.fires_on(tz, d) {
                if f >= start && f <= limit {
                    if best.map(|b| f < b).unwrap_or(true) {
                        best = Some(f);
                    }
                    if found_day.is_none() {
                        found_day = Some(d);
                    }
                    break;
                }
            }
            d = d.succ_opt()?;
        }
        best
    }

    /// The latest fire `s` with `after < s <= t` (SCS-10/SCS-11: an open window's start).
    pub fn latest_in(&self, tz: &Tz, after: DateTime<Utc>, t: DateTime<Utc>) -> Option<DateTime<Utc>> {
        let first = after.with_timezone(tz).date_naive().pred_opt()?;
        let mut d = t.with_timezone(tz).date_naive().succ_opt()?;
        let mut best: Option<DateTime<Utc>> = None;
        let mut found_day: Option<NaiveDate> = None;
        while d >= first {
            if let Some(fd) = found_day {
                if d < fd.pred_opt()? {
                    break;
                }
            }
            for f in self.fires_on(tz, d).into_iter().rev() {
                if f <= t && f > after {
                    if best.map(|b| f > b).unwrap_or(true) {
                        best = Some(f);
                    }
                    if found_day.is_none() {
                        found_day = Some(d);
                    }
                    break;
                }
            }
            d = d.pred_opt()?;
        }
        best
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn t(s: &str) -> DateTime<Utc> {
        DateTime::parse_from_rfc3339(s).unwrap().with_timezone(&Utc)
    }

    #[test]
    fn parsing() {
        assert!(parse("* * * * *").is_ok());
        assert!(parse("0 9 * * 1-5").is_ok());
        assert!(parse("0 0 * * 7").is_err());
        assert!(parse("@daily").is_err());
        assert!(parse("@every 1h").is_err());
        assert!(parse("* * * *").is_err());
        assert!(parse("*/0 * * * *").is_err());
        assert!(parse("5-2 * * * *").is_err());
        assert!(parse("1-2-3 * * * *").is_err());
        assert!(parse("1/2/3 * * * *").is_err());
        assert!(parse("60 * * * *").is_err());
        assert!(parse("0 0 * FOO *").is_err());
        assert!(parse("0 0 * jan-MAR sun").is_ok());
        assert!(parse("CRON_TZ=America/New_York 0 9 * * *").unwrap().tz.is_some());
        assert!(parse("TZ=Nowhere/Land 0 9 * * *").is_err());
    }

    #[test]
    fn next_fire() {
        let s = parse("0 9 * * 1-5").unwrap();
        // Saturday 2026-01-03 10:00 UTC -> Monday 2026-01-05 09:00
        assert_eq!(s.next(&chrono_tz::UTC, t("2026-01-03T10:00:00Z")), Some(t("2026-01-05T09:00:00Z")));
        let s = parse("0 0 29 2 *").unwrap();
        assert_eq!(s.next(&chrono_tz::UTC, t("2026-03-01T00:00:00Z")), Some(t("2028-02-29T00:00:00Z")));
        let s = parse("* * * * *").unwrap();
        assert_eq!(s.next(&chrono_tz::UTC, t("2026-03-01T00:00:00.5Z")), Some(t("2026-03-01T00:01:00Z")));
        assert_eq!(
            s.latest_in(&chrono_tz::UTC, t("2026-02-28T00:00:30Z"), t("2026-03-01T00:00:30Z")),
            Some(t("2026-03-01T00:00:00Z"))
        );
        // OR semantics
        let s = parse("0 0 1 * MON").unwrap();
        assert_eq!(s.next(&chrono_tz::UTC, t("2026-01-01T00:00:00Z")), Some(t("2026-01-05T00:00:00Z")));
        // */2 dom is restricted -> OR
        let s = parse("0 0 */2 * MON").unwrap();
        assert_eq!(s.next(&chrono_tz::UTC, t("2026-01-01T00:00:00Z")), Some(t("2026-01-03T00:00:00Z")));
    }

    #[test]
    fn dst() {
        let ny: Tz = "America/New_York".parse().unwrap();
        let s = parse("30 2 * * *").unwrap();
        // 2026-03-08 is the spring-forward day: 02:30 does not exist.
        assert_eq!(s.next(&ny, t("2026-03-08T05:00:00Z")), Some(t("2026-03-09T06:30:00Z")));
        let s = parse("30 1 * * *").unwrap();
        // 2026-11-01 fall back: 01:30 EDT (05:30Z) and 01:30 EST (06:30Z)
        assert_eq!(s.next(&ny, t("2026-11-01T05:00:00Z")), Some(t("2026-11-01T05:30:00Z")));
        assert_eq!(s.next(&ny, t("2026-11-01T05:30:00Z")), Some(t("2026-11-01T06:30:00Z")));
    }
}
