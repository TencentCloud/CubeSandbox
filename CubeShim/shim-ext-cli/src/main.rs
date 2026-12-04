// Copyright (c) 2026 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//
// Calls CubeShim's extension daemon socket directly
// (`/run/containerd/s/cube-shim-ext-<sandbox id>.sock`).

use std::os::unix::io::IntoRawFd;
use std::os::unix::net::UnixStream;

use anyhow::{bail, Context, Result};
use clap::Parser;
use protoc::shim_ext::HotplugVirtioFsRequest;
use protoc::shim_ext_ttrpc::ShimExtServiceClient;
use ttrpc::context;

#[derive(Parser)]
#[command(about = "Call CubeShim ShimExtService.HotplugVirtioFs")]
struct Args {
    /// Extension socket path or `unix:///path/to/sock`. Required unless `--sandbox-id` is set.
    #[arg(long)]
    socket: Option<String>,

    /// Sandbox id; resolves to `/run/containerd/s/cube-shim-ext-<id>.sock` when `--socket` is omitted.
    #[arg(long)]
    sandbox_id: Option<String>,

    /// Virtiofs tag. Also the device id.
    #[arg(long)]
    tag: String,

    /// Host directory to share.
    #[arg(long)]
    shared_dir: String,

    /// Absolute path inside the container.
    #[arg(long)]
    mount_path: String,

    /// Container id. Empty selects the sandbox's only container.
    #[arg(long, default_value = "")]
    container_id: String,

    /// Mount read-only.
    #[arg(long, default_value_t = false)]
    read_only: bool,
}

fn resolve_socket_path(args: &Args) -> Result<String> {
    if let Some(raw) = &args.socket {
        let trimmed = raw.trim();
        let path = trimmed.strip_prefix("unix://").unwrap_or(trimmed);
        if path.is_empty() {
            bail!("--socket must not be empty");
        }
        return Ok(path.to_string());
    }
    if let Some(id) = &args.sandbox_id {
        let id = id.trim();
        if id.is_empty() || id.contains('/') {
            bail!("invalid --sandbox-id {:?}", id);
        }
        return Ok(format!("/run/containerd/s/cube-shim-ext-{}.sock", id));
    }
    bail!("either --socket or --sandbox-id is required")
}

#[tokio::main(flavor = "current_thread")]
async fn main() -> Result<()> {
    let args = Args::parse();
    let sock_path = resolve_socket_path(&args)?;
    let stream =
        UnixStream::connect(&sock_path).with_context(|| format!("connect {}", sock_path))?;
    let conn = ttrpc::r#async::Client::new(stream.into_raw_fd());
    let client = ShimExtServiceClient::new(conn);

    let req = HotplugVirtioFsRequest {
        tag: args.tag,
        shared_dir: args.shared_dir,
        container_id: args.container_id,
        mount_path: args.mount_path,
        read_only: args.read_only,
        ..Default::default()
    };
    let ctx = context::with_timeout(60 * 1000 * 1000 * 1000);
    let resp = client
        .hotplug_virtio_fs(ctx, &req)
        .await
        .context("HotplugVirtioFs")?;
    println!("guest_mount_point={}", resp.guest_mount_point);
    Ok(())
}
