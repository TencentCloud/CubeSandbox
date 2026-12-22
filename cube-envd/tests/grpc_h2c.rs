// SPDX-License-Identifier: Apache-2.0
// Copyright (C) 2026 Tencent. All rights reserved.

//! Wire tests for native gRPC (HTTP/2 prior knowledge, h2c) against the
//! opt-in Rust daemon (`cube-envd`).
//!
//! CubeProxy's plaintext gRPC ingress (`:9090`) forwards native gRPC clients
//! with nginx `grpc_pass`, which always speaks HTTP/2 to the upstream. The
//! default envd shipped in standard template images (the Go daemon compiled
//! from e2b-dev/infra) only answers HTTP/1.1 and is therefore not reachable
//! through this ingress - that is the failure shape reported in #2889
//! (`grpc-status: 14 (UNAVAILABLE)`, "upstream sent too large http2 frame").
//! `cube-envd` - the opt-in Rust daemon injected via `cubemastercli tpl
//! create-from-image --enable-inject-envd --envd-path ...` - serves gRPC
//! over h2c on the same listener that already serves HTTP/1.1 Connect
//! traffic. These tests pin that opt-in daemon's contract so dependency or
//! feature drift that silently drops h2c support is caught.
//!
//! The client deliberately uses the raw `h2` crate instead of an HTTP client
//! facade: pulling a facade's `http2` feature would light up
//! `hyper-util/http2` for the whole test build via Cargo feature unification
//! and mask the production configuration, where only axum's own `http2`
//! feature decides whether envd serves h2c.

use std::time::Duration;

use bytes::Bytes;
use h2::client;
use http::Request;
use serde_json::{json, Value};
use std::path::Path;

mod support;

fn envelope(payload: &[u8]) -> Bytes {
    let mut body = vec![0u8];
    body.extend_from_slice(&(payload.len() as u32).to_be_bytes());
    body.extend_from_slice(payload);
    Bytes::from(body)
}

/// Dial envd with HTTP/2 prior knowledge (h2c, exactly what nginx `grpc_pass`
/// does toward the upstream).
async fn h2c_handshake(port: u16) -> h2::client::SendRequest<Bytes> {
    let tcp = tokio::net::TcpStream::connect(("127.0.0.1", port))
        .await
        .expect("tcp connect");
    let (send_request, connection) = client::handshake(tcp)
        .await
        .expect("h2c handshake must succeed (envd must serve HTTP/2 prior knowledge)");
    tokio::spawn(async move {
        if let Err(error) = connection.await {
            panic!("h2c connection failed: {error}");
        }
    });
    let mut send_request = send_request;
    send_request = send_request.ready().await.expect("h2 client ready");
    send_request
}

async fn grpc_call(
    send_request: &mut h2::client::SendRequest<Bytes>,
    port: u16,
    path: &str,
    payload: &[u8],
) -> http::Response<h2::RecvStream> {
    let request = Request::builder()
        .method(http::Method::POST)
        .uri(format!("http://127.0.0.1:{port}{path}"))
        .header("content-type", "application/grpc+json")
        .header("te", "trailers")
        .body(())
        .unwrap();
    let (response, mut send_stream) = send_request
        .send_request(request, false)
        .expect("send gRPC request");
    let _ = send_stream.send_data(envelope(payload), true);
    tokio::time::timeout(Duration::from_secs(10), response)
        .await
        .expect("gRPC response must not hang")
        .expect("gRPC response")
}

/// Collect every length-prefixed gRPC message and assert the stream closes
/// with a `grpc-status: 0` trailer.
async fn read_grpc_messages(mut body: h2::RecvStream) -> Vec<Vec<u8>> {
    let messages = read_grpc_frames(&mut body, usize::MAX).await;
    let trailers = tokio::time::timeout(Duration::from_secs(10), body.trailers())
        .await
        .expect("gRPC trailers must not hang")
        .expect("gRPC stream must end cleanly")
        .expect("gRPC stream must end with trailers");
    assert_eq!(
        trailers
            .get("grpc-status")
            .map(|value| value.to_str().unwrap()),
        Some("0"),
        "gRPC stream must end with grpc-status 0"
    );
    messages
}

/// Read at most `limit` length-prefixed gRPC messages from an open stream.
async fn read_grpc_frames(body: &mut h2::RecvStream, limit: usize) -> Vec<Vec<u8>> {
    let mut messages = Vec::new();
    let mut buffer: Vec<u8> = Vec::new();
    while messages.len() < limit {
        while buffer.len() >= 5 && messages.len() < limit {
            let length = u32::from_be_bytes(buffer[1..5].try_into().unwrap()) as usize;
            if buffer.len() < 5 + length {
                break;
            }
            messages.push(buffer[5..5 + length].to_vec());
            buffer.drain(..5 + length);
        }
        if messages.len() >= limit {
            break;
        }
        let chunk = tokio::time::timeout(Duration::from_secs(10), body.data())
            .await
            .expect("gRPC DATA frames must not hang");
        let Some(chunk) = chunk else {
            break;
        };
        let chunk = chunk.expect("gRPC stream must stay readable");
        let size = chunk.len();
        buffer.extend_from_slice(&chunk);
        let _ = body.flow_control().release_capacity(size);
    }
    messages
}

#[tokio::test]
async fn grpc_unary_list_round_trip_over_h2c() {
    let (port, _, server) =
        support::spawn_envd_with_state(cube_envd::server::ServerPhase::Ready).await;
    let mut send_request = h2c_handshake(port).await;

    let response = grpc_call(&mut send_request, port, "/process.Process/List", b"{}").await;
    assert_eq!(response.status(), 200);
    let content_type = response
        .headers()
        .get("content-type")
        .expect("gRPC responses carry a content-type")
        .to_str()
        .unwrap()
        .to_owned();
    assert!(
        content_type.starts_with("application/grpc"),
        "unexpected response content-type: {content_type}"
    );
    assert!(
        response.headers().get("grpc-status").is_none(),
        "a successful gRPC response reports grpc-status in trailers, not headers"
    );

    let messages = read_grpc_messages(response.into_body()).await;
    assert_eq!(messages.len(), 1, "unary List returns exactly one message");
    let value: Value =
        serde_json::from_slice(&messages[0]).expect("grpc+json payload must be valid JSON");
    if let Some(processes) = value.get("processes") {
        assert!(processes.is_array(), "processes must be an array: {value}");
    }
    // Protobuf-style JSON omits empty repeated fields; a non-error payload
    // must be a JSON object without a Connect/gRPC error marker.
    assert!(
        value.get("code").is_none(),
        "List payload must not be an error object: {value}"
    );
    server.abort();
}

/// Open a server-streaming WatchDir RPC over h2c and return the response.
async fn watch_dir_over_h2c(
    port: u16,
    path: &Path,
    recursive: bool,
) -> http::Response<h2::RecvStream> {
    let mut send_request = h2c_handshake(port).await;
    let request_json = json!({"path": path, "recursive": recursive}).to_string();
    grpc_call(
        &mut send_request,
        port,
        "/filesystem.Filesystem/WatchDir",
        request_json.as_bytes(),
    )
    .await
}

#[tokio::test]
async fn grpc_server_streaming_watch_dir_over_h2c() {
    let dir = tempfile::tempdir().unwrap();
    let (port, server) = support::spawn_daemon().await;

    let response = watch_dir_over_h2c(port, dir.path(), true).await;
    assert_eq!(response.status(), 200);
    let content_type = response
        .headers()
        .get("content-type")
        .expect("gRPC responses carry a content-type")
        .to_str()
        .unwrap()
        .to_owned();
    assert!(content_type.starts_with("application/grpc"));
    assert!(
        response.headers().get("grpc-status").is_none(),
        "WatchDir must not fail with a trailers-only error over h2c"
    );

    // The synthetic start event must arrive over the gRPC stream without any
    // filesystem activity, proving the server-streaming h2c path is live.
    let mut body = response.into_body();
    let messages = read_grpc_frames(&mut body, 1).await;
    assert_eq!(messages.len(), 1, "WatchDir must stream the start event");
    let value: Value = serde_json::from_slice(&messages[0]).expect("grpc+json frame must be JSON");
    assert_eq!(
        value,
        json!({"start": {}}),
        "first stream frame must be the start event"
    );
    server.abort();
}

/// The h1 Connect path keeps working on the same listener: enabling h2c
/// must not disturb HTTP/1.1 SDK traffic.
#[tokio::test]
async fn http1_connect_list_still_works_on_same_listener() {
    let (port, _, server) =
        support::spawn_envd_with_state(cube_envd::server::ServerPhase::Ready).await;
    let client = reqwest::Client::builder().no_proxy().build().unwrap();
    let response = client
        .post(format!("http://127.0.0.1:{port}/process.Process/List"))
        .header("content-type", "application/json")
        .header("connect-protocol-version", "1")
        .body("{}")
        .send()
        .await
        .unwrap();
    assert_eq!(response.status(), 200);
    let body: Value = response.json().await.unwrap();
    if let Some(processes) = body.get("processes") {
        assert!(processes.is_array());
    }
    assert!(body.get("code").is_none(), "unexpected error body: {body}");
    server.abort();
}
