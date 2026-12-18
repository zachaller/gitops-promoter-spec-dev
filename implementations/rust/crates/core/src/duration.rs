//! Durations (common.md C-60, C-61): Go `time.ParseDuration` / `time.Duration.String` semantics.
//! Durations are signed nanosecond counts (`i64`), like Go.

use std::time::Duration as StdDuration;

/// Parses a Go duration string. Errors mimic Go (`time: invalid duration "x"`).
pub fn parse_go_duration(s: &str) -> Result<i64, String> {
    let orig = s;
    let quoted = crate::names::go_quote(orig);
    let mut s = s;
    let mut neg = false;
    if let Some(rest) = s.strip_prefix('-') {
        neg = true;
        s = rest;
    } else if let Some(rest) = s.strip_prefix('+') {
        s = rest;
    }
    if s == "0" {
        return Ok(0);
    }
    if s.is_empty() {
        return Err(format!("time: invalid duration {quoted}"));
    }
    let mut total: u128 = 0;
    let bytes = s.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        // number
        if !(bytes[i] == b'.' || bytes[i].is_ascii_digit()) {
            return Err(format!("time: invalid duration {quoted}"));
        }
        let start = i;
        while i < bytes.len() && bytes[i].is_ascii_digit() {
            i += 1;
        }
        let int_part = &s[start..i];
        let mut frac_part = "";
        let mut had_dot = false;
        if i < bytes.len() && bytes[i] == b'.' {
            had_dot = true;
            i += 1;
            let fs = i;
            while i < bytes.len() && bytes[i].is_ascii_digit() {
                i += 1;
            }
            frac_part = &s[fs..i];
        }
        if int_part.is_empty() && frac_part.is_empty() {
            return Err(format!("time: invalid duration {quoted}"));
        }
        let _ = had_dot;
        // unit
        let us = i;
        while i < bytes.len() && !(bytes[i] == b'.' || bytes[i].is_ascii_digit()) {
            i += 1;
        }
        let unit = &s[us..i];
        if unit.is_empty() {
            return Err(format!("time: missing unit in duration {quoted}"));
        }
        let unit_ns: u128 = match unit {
            "ns" => 1,
            "us" | "µs" | "μs" => 1_000,
            "ms" => 1_000_000,
            "s" => 1_000_000_000,
            "m" => 60_000_000_000,
            "h" => 3_600_000_000_000,
            _ => return Err(format!("time: unknown unit {} in duration {quoted}", crate::names::go_quote(unit))),
        };
        let iv: u128 = if int_part.is_empty() {
            0
        } else {
            int_part.parse::<u128>().map_err(|_| format!("time: invalid duration {quoted}"))?
        };
        let mut v = iv.checked_mul(unit_ns).ok_or_else(|| format!("time: invalid duration {quoted}"))?;
        if !frac_part.is_empty() {
            // fractional part: frac * unit / 10^len, truncated (Go rounds down similarly)
            let mut scale: f64 = 1.0;
            let mut f: u128 = 0;
            for c in frac_part.bytes().take(30) {
                f = f * 10 + (c - b'0') as u128;
                scale *= 10.0;
            }
            let add = (f as f64) * (unit_ns as f64 / scale);
            v += add as u128;
        }
        total = total.checked_add(v).ok_or_else(|| format!("time: invalid duration {quoted}"))?;
        if total > i64::MAX as u128 + if neg { 1 } else { 0 } {
            return Err(format!("time: invalid duration {quoted}"));
        }
    }
    if neg {
        Ok(-(total as i128) as i64)
    } else {
        Ok(total as i64)
    }
}

/// Canonical form (C-61), Go's `time.Duration.String()`.
pub fn format_go_duration(d: i64) -> String {
    if d == 0 {
        return "0s".into();
    }
    let neg = d < 0;
    let u: u64 = if neg { (d as i128).unsigned_abs() as u64 } else { d as u64 };
    let mut out = String::new();
    if u < 1_000_000_000 {
        // ns, µs, ms
        let (unit, prec) = if u < 1_000 {
            ("ns", 0)
        } else if u < 1_000_000 {
            ("µs", 3)
        } else {
            ("ms", 6)
        };
        out.push_str(&fmt_frac(u, prec));
        out.push_str(unit);
    } else {
        let total_secs = u / 1_000_000_000;
        let frac = u % 1_000_000_000;
        let h = total_secs / 3600;
        let m = (total_secs / 60) % 60;
        let s = total_secs % 60;
        if h > 0 {
            out.push_str(&format!("{h}h"));
        }
        if h > 0 || m > 0 {
            out.push_str(&format!("{m}m"));
        }
        out.push_str(&fmt_frac(s * 1_000_000_000 + frac, 9));
        out.push('s');
    }
    if neg {
        format!("-{out}")
    } else {
        out
    }
}

/// Formats `v / 10^prec` with trailing zeros of the fraction removed.
fn fmt_frac(v: u64, prec: u32) -> String {
    if prec == 0 {
        return v.to_string();
    }
    let p = 10u64.pow(prec);
    let int = v / p;
    let frac = v % p;
    if frac == 0 {
        return int.to_string();
    }
    let mut fs = format!("{:0width$}", frac, width = prec as usize);
    while fs.ends_with('0') {
        fs.pop();
    }
    format!("{int}.{fs}")
}

/// Converts a non-negative nanosecond count to a std Duration (negative becomes zero).
pub fn to_std(ns: i64) -> StdDuration {
    if ns <= 0 {
        StdDuration::ZERO
    } else {
        StdDuration::from_nanos(ns as u64)
    }
}

/// Parses a duration string straight into a std Duration (negative values become zero).
pub fn parse_std(s: &str) -> Result<StdDuration, String> {
    parse_go_duration(s).map(to_std)
}

/// Formats a std Duration canonically.
pub fn format_std(d: StdDuration) -> String {
    format_go_duration(d.as_nanos().min(i64::MAX as u128) as i64)
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn roundtrip() {
        for (s, want) in [
            ("1h", "1h0m0s"),
            ("24h", "24h0m0s"),
            ("90m", "1h30m0s"),
            ("125s", "2m5s"),
            ("10s", "10s"),
            ("1.5s", "1.5s"),
            ("59m59.25s", "59m59.25s"),
            ("0", "0s"),
            ("1.5ms", "1.5ms"),
            ("250us", "250µs"),
            ("2h45m30.5s", "2h45m30.5s"),
            ("-5s", "-5s"),
            ("500ms", "500ms"),
            ("1.5h", "1h30m0s"),
        ] {
            assert_eq!(format_go_duration(parse_go_duration(s).unwrap()), want, "{s}");
        }
        assert!(parse_go_duration("abc").is_err());
        assert!(parse_go_duration("5").is_err());
        assert!(parse_go_duration("").is_err());
    }
}
