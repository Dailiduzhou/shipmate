use axum::{routing::get, Router};
use std::net::SocketAddr;
use tokio::signal::unix::{signal, SignalKind};

async fn livez() -> &'static str {
    "ok"
}

async fn readyz() -> &'static str {
    "ok"
}

async fn version() -> &'static str {
    env!("CARGO_PKG_VERSION")
}

fn database_url() -> String {
    std::env::var("GRADES_DATABASE_URL").unwrap_or_default()
}

pub async fn wait_for_shutdown() {
    let mut sig = signal(SignalKind::terminate()).expect("install SIGTERM handler");
    sig.recv().await;
}

#[tokio::main]
async fn main() {
    let listener = tokio::net::TcpListener::bind(("0.0.0.0", 8081)).await.unwrap();
    let app = Router::new()
        .route("/livez", get(livez))
        .route("/readyz", get(readyz))
        .route("/version", get(version));
    axum::serve(listener, app).await.unwrap();
}
