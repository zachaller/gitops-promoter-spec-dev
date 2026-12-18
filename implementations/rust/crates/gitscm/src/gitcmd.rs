//! Running the `git` command line tool (git.md GIT-2, GIT-3, GIT-5, GIT-6, GIT-11).

use promoter_core::Error;
use std::path::Path;
use std::process::Stdio;
use std::time::Duration;
use tokio::io::AsyncWriteExt;

/// Credentials for git traffic (GIT-5, GIT-6).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct GitAuth {
    /// Basic user; `None` = send no credentials.
    pub user: Option<String>,
    pub password: String,
    /// Extra header sent on every request whose URL starts with the prefix: `(url prefix, "Name: value")`.
    pub header: Option<(String, String)>,
}

pub struct GitOut {
    pub code: i32,
    pub stdout: Vec<u8>,
    pub stderr: String,
}

impl GitOut {
    pub fn stdout_str(&self) -> String {
        String::from_utf8_lossy(&self.stdout).into_owned()
    }
    /// git's message: stderr trimmed (or the exit code when stderr is empty).
    pub fn err_text(&self) -> String {
        let s = self.stderr.trim();
        if s.is_empty() {
            format!("git exited with status {}", self.code)
        } else {
            s.to_string()
        }
    }
}

const HELPER: &str = "!f() { test \"$1\" = get || exit 0; echo \"username=$PROMOTER_GIT_USERNAME\"; echo \"password=$PROMOTER_GIT_PASSWORD\"; }; f";

/// Runs `git <args>` with `GIT_DIR=<dir>` (when given). Never prompts (GIT-3). The environment of the
/// process (GIT_SSL_CAINFO, SSL_CERT_FILE, proxies) is inherited (GIT-2).
pub async fn run(dir: Option<&Path>, auth: &GitAuth, args: &[&str], stdin: Option<&[u8]>) -> Result<GitOut, Error> {
    let mut cmd = tokio::process::Command::new("git");
    cmd.args(args)
        .env("GIT_TERMINAL_PROMPT", "0")
        .env("GCM_INTERACTIVE", "never")
        .env("GIT_ASKPASS", "")
        .env("SSH_ASKPASS", "")
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_CONFIG_GLOBAL", "/dev/null")
        .env("LC_ALL", "C")
        .env("LANGUAGE", "C")
        .env("GIT_AUTHOR_NAME", "GitOps Promoter")
        .env("GIT_AUTHOR_EMAIL", "GitOpsPromoter@argoproj.io")
        .env("GIT_COMMITTER_NAME", "GitOps Promoter")
        .env("GIT_COMMITTER_EMAIL", "GitOpsPromoter@argoproj.io")
        .env_remove("GIT_INDEX_FILE")
        .env_remove("GIT_WORK_TREE")
        .env_remove("GIT_AUTHOR_DATE")
        .env_remove("GIT_COMMITTER_DATE")
        .stdin(if stdin.is_some() { Stdio::piped() } else { Stdio::null() })
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    match dir {
        Some(d) => {
            cmd.env("GIT_DIR", d).current_dir(d);
        }
        None => {
            cmd.env_remove("GIT_DIR").current_dir(std::env::temp_dir());
        }
    }
    let mut cfg: Vec<(String, String)> = vec![
        ("credential.helper".into(), String::new()),
        ("core.askPass".into(), String::new()),
        ("gc.auto".into(), "0".into()),
        ("maintenance.auto".into(), "false".into()),
        ("fetch.writeCommitGraph".into(), "false".into()),
        ("core.hooksPath".into(), "/dev/null".into()),
        ("advice.detachedHead".into(), "false".into()),
        ("http.lowSpeedLimit".into(), "1".into()),
        ("http.lowSpeedTime".into(), "60".into()),
    ];
    if let Some(user) = &auth.user {
        cfg.push(("credential.helper".into(), HELPER.into()));
        cmd.env("PROMOTER_GIT_USERNAME", user).env("PROMOTER_GIT_PASSWORD", &auth.password);
    }
    if let Some((prefix, header)) = &auth.header {
        cfg.push((format!("http.{prefix}.extraHeader"), header.clone()));
    }
    cmd.env("GIT_CONFIG_COUNT", cfg.len().to_string());
    for (i, (k, v)) in cfg.iter().enumerate() {
        cmd.env(format!("GIT_CONFIG_KEY_{i}"), k).env(format!("GIT_CONFIG_VALUE_{i}"), v);
    }
    let mut child = cmd.spawn().map_err(|e| Error::new(format!("failed to run git: {e}")))?;
    if let Some(input) = stdin {
        if let Some(mut si) = child.stdin.take() {
            si.write_all(input).await.map_err(|e| Error::new(format!("failed to write to git: {e}")))?;
            drop(si);
        }
    }
    let out = match tokio::time::timeout(Duration::from_secs(300), child.wait_with_output()).await {
        Ok(r) => r.map_err(|e| Error::new(format!("git failed: {e}")))?,
        Err(_) => return Err(Error::new(format!("git {} timed out", args.first().copied().unwrap_or("")))),
    };
    let g = GitOut {
        code: out.status.code().unwrap_or(-1),
        stdout: out.stdout,
        stderr: String::from_utf8_lossy(&out.stderr).into_owned(),
    };
    if g.code != 0 {
        tracing::debug!(args = ?args, code = g.code, stderr = %g.stderr.trim(), "git failed");
    }
    Ok(g)
}
