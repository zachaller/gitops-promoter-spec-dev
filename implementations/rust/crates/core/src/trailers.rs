//! Commit-message trailers (`git.md` GIT-35, GIT-37), computed with `git interpret-trailers` so the
//! result is exactly git's. Runs git with no system/global configuration.

use crate::errors::Error;
use crate::services::Trailers;
use std::process::Stdio;
use tokio::io::AsyncWriteExt;

async fn run_interpret(args: &[&str], input: &str) -> Result<String, Error> {
    let mut cmd = tokio::process::Command::new("git");
    cmd.arg("interpret-trailers")
        .args(args)
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_CONFIG_GLOBAL", "/dev/null")
        .env_remove("GIT_DIR")
        .current_dir("/")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    let mut child = cmd.spawn().map_err(|e| Error::new(format!("failed to run git interpret-trailers: {e}")))?;
    if let Some(mut stdin) = child.stdin.take() {
        stdin.write_all(input.as_bytes()).await.map_err(|e| Error::new(format!("failed to write to git: {e}")))?;
        drop(stdin);
    }
    let out = child.wait_with_output().await.map_err(|e| Error::new(format!("git interpret-trailers failed: {e}")))?;
    if !out.status.success() {
        return Err(Error::new(format!(
            "git interpret-trailers failed: {}",
            String::from_utf8_lossy(&out.stderr).trim()
        )));
    }
    Ok(String::from_utf8_lossy(&out.stdout).into_owned())
}

/// The trailers of `message` in order (GIT-35): `(key, value)` pairs, trimmed; lines without `:` ignored.
pub async fn parse_trailer_list(message: &str) -> Result<Vec<(String, String)>, Error> {
    let out = run_interpret(&["--only-trailers"], message).await?;
    let mut v = Vec::new();
    for line in out.trim().lines() {
        if let Some(i) = line.find(':') {
            v.push((line[..i].trim().to_string(), line[i + 1..].trim().to_string()));
        }
    }
    Ok(v)
}

/// The trailers of `message` as a map key -> values (values keep their order).
pub async fn parse_trailers(message: &str) -> Result<Trailers, Error> {
    let mut m = Trailers::new();
    for (k, v) in parse_trailer_list(message).await? {
        m.entry(k).or_default().push(v);
    }
    Ok(m)
}

/// Adds trailer `key: value` to `message` like `git interpret-trailers --trailer "key: value"`, with
/// leading and trailing whitespace of the result removed (GIT-37, pull-request.md PR-30).
pub async fn add_trailer(message: &str, key: &str, value: &str) -> Result<String, Error> {
    let t = format!("{key}: {value}");
    let out = run_interpret(&["--trailer", &t], message).await?;
    Ok(out.trim().to_string())
}

#[cfg(test)]
mod tests {
    use super::*;
    #[tokio::test]
    async fn trailers() {
        let m = parse_trailers("Subject\n\nBody\n\nA: 1\nB: 2\nA: 3\n").await.unwrap();
        assert_eq!(m.get("A").unwrap(), &vec!["1".to_string(), "3".to_string()]);
        assert_eq!(add_trailer("Subject\n\nBody text\n", "K", "v").await.unwrap(), "Subject\n\nBody text\n\nK: v");
        assert_eq!(add_trailer("", "K", "v").await.unwrap(), "K: v");
        assert_eq!(add_trailer("S\n\nX: 1\n", "K", "v").await.unwrap(), "S\n\nX: 1\nK: v");
        // a body that is a single paragraph of trailers is the title: no trailers (GCS-12)
        assert!(parse_trailers("Signed-off-by: a\n").await.unwrap().is_empty());
    }
}

/// Values of trailer / history-note key `k` (common.md C-63): the key spelled exactly `k` if present, else a
/// key equal to `k` ignoring case (history notes are decoded with [`crate::jsonci`], so there is at most one).
pub fn get_ci<'a>(t: &'a crate::services::Trailers, k: &str) -> Option<&'a Vec<String>> {
    if let Some(v) = t.get(k) {
        return Some(v);
    }
    t.iter()
        .filter(|(key, _)| key.eq_ignore_ascii_case(k) || key.to_lowercase() == k.to_lowercase())
        .map(|(_, v)| v)
        .last()
}

/// Whether trailer / history-note key `k` is present, ignoring case (C-63).
pub fn has_ci(t: &crate::services::Trailers, k: &str) -> bool {
    get_ci(t, k).is_some()
}
