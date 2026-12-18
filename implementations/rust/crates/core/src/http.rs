//! HTTPS client construction (common.md C-8, scm.md SCM-3).

/// Parses the certificates of a PEM bundle. Returns an error if none can be parsed.
pub fn parse_pem_certs(pem: &[u8]) -> Result<Vec<reqwest::Certificate>, String> {
    let certs = reqwest::Certificate::from_pem_bundle(pem).map_err(|e| e.to_string())?;
    if certs.is_empty() {
        return Err("no certificate found".into());
    }
    Ok(certs)
}

/// A client builder trusting only the given PEM bundle (or the system roots when `None`).
pub fn client_builder(ca_pem: Option<&[u8]>) -> reqwest::ClientBuilder {
    let mut b = reqwest::Client::builder();
    if let Some(pem) = ca_pem {
        b = b.tls_built_in_root_certs(false);
        if let Ok(certs) = parse_pem_certs(pem) {
            for c in certs {
                b = b.add_root_certificate(c);
            }
        }
    }
    b
}
