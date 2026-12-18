//! The GitOps Promoter controller process (common.md C-1 .. C-17, C-28).

mod base;

use kube::config::{KubeConfigOptions, Kubeconfig};
use promoter_core::config::StartupSettings;
use promoter_core::k8s::{api_error_text, is_not_found};
use promoter_core::names::CC_NAME;
use promoter_core::types::ControllerConfiguration;
use promoter_core::Context;
use std::process::exit;
use std::sync::Arc;
use std::time::{Duration, Instant};

fn fatal(msg: impl std::fmt::Display) -> ! {
    eprintln!("fatal: {msg}");
    tracing::error!("fatal: {msg}");
    exit(1);
}

/// Version: `PROMOTER_VERSION` at build time, else the crate version.
const VERSION: &str = match option_env!("PROMOTER_VERSION") {
    Some(v) => v,
    None => env!("CARGO_PKG_VERSION"),
};

fn main() {
    if std::env::args().nth(1).as_deref() == Some("--version") {
        println!("{VERSION}");
        return;
    }
    tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_env("PROMOTER_LOG")
                .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info")),
        )
        .with_writer(std::io::stderr)
        .with_ansi(std::io::IsTerminal::is_terminal(&std::io::stderr()))
        .init();
    let rt = tokio::runtime::Builder::new_multi_thread()
        .worker_threads(4)
        .enable_all()
        .build()
        .unwrap_or_else(|e| fatal(format!("failed to start runtime: {e}")));
    rt.block_on(run());
}

/// `PROMOTER_WEBHOOK_RECEIVER_ADDR` (C-7): `host:port`, `:port` = all interfaces; default `:3333`.
fn webhook_addr() -> String {
    let a = std::env::var("PROMOTER_WEBHOOK_RECEIVER_ADDR").unwrap_or_default();
    let a = if a.trim().is_empty() { ":3333".to_string() } else { a.trim().to_string() };
    if let Some(port) = a.strip_prefix(':') {
        format!("0.0.0.0:{port}")
    } else {
        a
    }
}

async fn run() {
    // C-1, C-2: kubeconfig current context and its namespace.
    let kc = Kubeconfig::read().unwrap_or_else(|e| fatal(format!("failed to read kubeconfig: {e}")));
    let current = kc.current_context.clone().unwrap_or_default();
    let namespace = kc
        .contexts
        .iter()
        .find(|c| c.name == current)
        .and_then(|c| c.context.as_ref())
        .and_then(|c| c.namespace.clone())
        .filter(|n| !n.is_empty())
        .unwrap_or_else(|| fatal("the kubeconfig's current context sets no namespace"));

    // C-8: trusted CAs.
    let ca_pem = match std::env::var("SSL_CERT_FILE") {
        Ok(path) if !path.is_empty() => {
            let pem =
                std::fs::read(&path).unwrap_or_else(|e| fatal(format!("failed to read SSL_CERT_FILE {path}: {e}")));
            if let Err(e) = promoter_core::http::parse_pem_certs(&pem) {
                fatal(format!("SSL_CERT_FILE {path} holds no usable certificate: {e}"));
            }
            Some(pem)
        }
        _ => None,
    };

    let config = kube::Config::from_custom_kubeconfig(kc, &KubeConfigOptions::default())
        .await
        .unwrap_or_else(|e| fatal(format!("failed to load kubeconfig: {e}")));
    let client = kube::Client::try_from(config).unwrap_or_else(|e| fatal(format!("failed to create client: {e}")));

    // C-9: read the ControllerConfiguration (API server unreachable for 15 s, or missing: exit non-zero).
    let api: kube::Api<ControllerConfiguration> = kube::Api::namespaced(client.clone(), &namespace);
    let started = Instant::now();
    let cc = loop {
        match api.get(CC_NAME).await {
            Ok(cc) => break cc,
            Err(e) if is_not_found(&e) => fatal(format!(
                "failed to get global promotion configuration: controllerconfigurations.promoter.argoproj.io \"{CC_NAME}\" not found"
            )),
            Err(e) => {
                if started.elapsed() > Duration::from_secs(15) {
                    fatal(format!("failed to read ControllerConfiguration: {}", api_error_text(&e)));
                }
                tracing::warn!(error = %api_error_text(&e), "reading ControllerConfiguration failed; retrying");
                tokio::time::sleep(Duration::from_millis(500)).await;
            }
        }
    };
    let instance_id = cc.spec.instance_id.clone().filter(|s| !s.is_empty());
    let startup = StartupSettings::from_spec(&cc.spec);
    tracing::info!(version = VERSION, namespace = %namespace, instance_id = ?instance_id, "starting");

    let ctx = Context::new(client, namespace, instance_id, startup, ca_pem);

    // Services and controllers (handlers must be registered before the caches start).
    promoter_gitscm::install(&ctx);
    base::register(&ctx);
    promoter_promotion::register(&ctx);
    promoter_pullrequest::register(&ctx);
    promoter_gates::register(&ctx);

    promoter_core::cache::Cache::start(&ctx);
    if tokio::time::timeout(Duration::from_secs(90), ctx.cache.wait_synced()).await.is_err() {
        tracing::warn!("caches not synced after 90s; starting anyway");
    }
    ctx.start_queues();

    // C-7: webhook receiver (the open port means "start-up is done", C-9).
    let addr = webhook_addr();
    let listener = tokio::net::TcpListener::bind(&addr)
        .await
        .unwrap_or_else(|e| fatal(format!("failed to listen on webhook receiver address {addr}: {e}")));
    tracing::info!(%addr, "webhook receiver listening");
    tokio::spawn(promoter_pullrequest::webhook::serve(ctx.clone(), listener));

    wait_for_stop(&ctx).await;
    exit(0);
}

/// C-3: SIGTERM / SIGINT, or a drift shutdown (C-28) cancelling `ctx.shutdown`.
async fn wait_for_stop(ctx: &Arc<Context>) {
    use tokio::signal::unix::{signal, SignalKind};
    let mut term = signal(SignalKind::terminate()).unwrap_or_else(|e| fatal(format!("signal: {e}")));
    let mut int = signal(SignalKind::interrupt()).unwrap_or_else(|e| fatal(format!("signal: {e}")));
    tokio::select! {
        _ = term.recv() => tracing::info!("SIGTERM received; exiting"),
        _ = int.recv() => tracing::info!("SIGINT received; exiting"),
        _ = ctx.shutdown.cancelled() => {
            // Give the drift evaluation a moment to finish its status write.
            tokio::time::sleep(Duration::from_secs(2)).await;
        }
    }
    ctx.shutdown.cancel();
}
