// Copyright (C) 2026 Tencent. All rights reserved.
// Author: Chengguang Xu <charliecgxu@tencent.com>
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

//! Listen for shared-volume file operations and apply them to `--dir`.

use std::env;
use std::net::SocketAddr;
use std::path::PathBuf;
use std::process::ExitCode;

use tokio::net::{lookup_host, TcpListener};

#[tokio::main]
async fn main() -> ExitCode {
    match run().await {
        Ok(()) => ExitCode::SUCCESS,
        Err(message) => {
            eprintln!("cubestor-shared-fs-grpc: {message}");
            ExitCode::from(1)
        }
    }
}

struct CliArgs {
    listen: String,
    dir: PathBuf,
    allow_non_loopback: bool,
    fast_clone: bool,
}

fn parse_bool(value: &str) -> Result<bool, String> {
    match value {
        "1" | "true" | "yes" | "on" => Ok(true),
        "0" | "false" | "no" | "off" => Ok(false),
        other => Err(format!("invalid boolean '{other}'")),
    }
}

fn parse_args<I>(mut args: I) -> Result<Option<CliArgs>, String>
where
    I: Iterator<Item = String>,
{
    let mut listen = "127.0.0.1:50051".to_string();
    let mut dir: Option<String> = None;
    let mut allow_non_loopback = false;
    let mut fast_clone = true;
    while let Some(arg) = args.next() {
        match arg.as_str() {
            "--listen" => {
                listen = args
                    .next()
                    .ok_or_else(|| "--listen requires ADDR:PORT".to_string())?;
            }
            "--dir" => {
                dir = Some(
                    args.next()
                        .ok_or_else(|| "--dir requires a path".to_string())?,
                );
            }
            "--allow-non-loopback" => {
                allow_non_loopback = true;
            }
            "--fast-clone" => {
                let raw = args
                    .next()
                    .ok_or_else(|| "--fast-clone requires true|false".to_string())?;
                fast_clone = parse_bool(&raw)?;
            }
            other if other.starts_with("--fast-clone=") => {
                let raw = &other["--fast-clone=".len()..];
                fast_clone = parse_bool(raw)?;
            }
            "--no-fast-clone" => {
                fast_clone = false;
            }
            "-h" | "--help" => {
                println!(
                    "Usage: cubestor-shared-fs-grpc --dir PATH [--listen ADDR:PORT] [--allow-non-loopback] [--fast-clone=BOOL | --no-fast-clone]\n\
                     \n\
                     Forwards shared volume listing, open/read/write/sync, and namespace calls \
                     to files in PATH.\n\
                     \n\
                     By default --listen only accepts loopback addresses because this reference \
                     gRPC service has no built-in TLS or authentication. Pass --allow-non-loopback \
                     to bind a non-loopback address inside a trusted isolated network.\n\
                     Pass --fast-clone=false (or --no-fast-clone) to omit CAP_FAST_CLONE and \
                     disable new hard-link clones on backing stores without fast CoW copy."
                );
                return Ok(None);
            }
            other => return Err(format!("unknown option '{other}'")),
        }
    }
    let dir = dir.ok_or_else(|| "--dir is required".to_string())?;
    Ok(Some(CliArgs {
        listen,
        dir: PathBuf::from(dir),
        allow_non_loopback,
        fast_clone,
    }))
}

async fn resolve_listen_addr(listen: &str, allow_non_loopback: bool) -> Result<SocketAddr, String> {
    let addrs: Vec<SocketAddr> = match listen.parse::<SocketAddr>() {
        Ok(addr) => vec![addr],
        Err(_) => lookup_host(listen)
            .await
            .map_err(|error| format!("resolve listen address {listen}: {error}"))?
            .collect(),
    };
    let Some(&first) = addrs.first() else {
        return Err(format!("listen address {listen} resolved to no addresses"));
    };
    if !allow_non_loopback {
        if let Some(non_loopback) = addrs.iter().find(|addr| !addr.ip().is_loopback()) {
            return Err(format!(
                "listen address {non_loopback} must be loopback (pass --allow-non-loopback to override; gRPC has no built-in TLS or auth)"
            ));
        }
    }
    Ok(first)
}

async fn run() -> Result<(), String> {
    let Some(cfg) = parse_args(env::args().skip(1))? else {
        return Ok(());
    };
    let addr = resolve_listen_addr(&cfg.listen, cfg.allow_non_loopback).await?;
    let listener = TcpListener::bind(addr)
        .await
        .map_err(|error| format!("listen on {addr}: {error}"))?;
    let bound = listener
        .local_addr()
        .map_err(|error| format!("local address: {error}"))?;
    if !bound.ip().is_loopback() {
        eprintln!(
            "cubestor-shared-fs-grpc: WARNING: listening on non-loopback address {bound} without TLS or authentication"
        );
    }
    eprintln!(
        "cubestor-shared-fs-grpc listening on {bound} dir {} fast-clone {}",
        cfg.dir.display(),
        cfg.fast_clone
    );
    cubestor_shared_fs_grpc::client::serve_listener_with_options(cfg.dir, listener, cfg.fast_clone)
        .await
        .map_err(|error| error.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test]
    async fn listen_defaults_to_loopback_unless_explicitly_allowed() {
        assert!(resolve_listen_addr("127.0.0.1:50051", false).await.is_ok());
        assert!(resolve_listen_addr("[::1]:50051", false).await.is_ok());

        let err = resolve_listen_addr("0.0.0.0:50051", false)
            .await
            .unwrap_err();
        assert!(err.contains("--allow-non-loopback"), "{err}");
        assert!(resolve_listen_addr("[::]:50051", false).await.is_err());
        assert!(resolve_listen_addr("10.0.0.1:50051", false).await.is_err());

        assert_eq!(
            resolve_listen_addr("0.0.0.0:50051", true).await.unwrap(),
            "0.0.0.0:50051".parse::<SocketAddr>().unwrap()
        );
        assert_eq!(
            resolve_listen_addr("10.0.0.1:50051", true).await.unwrap(),
            "10.0.0.1:50051".parse::<SocketAddr>().unwrap()
        );
    }

    #[test]
    fn parse_args_recognizes_allow_non_loopback() {
        let cfg = parse_args(
            [
                "--dir",
                "/tmp",
                "--listen",
                "0.0.0.0:50051",
                "--allow-non-loopback",
            ]
            .into_iter()
            .map(String::from),
        )
        .unwrap()
        .unwrap();
        assert_eq!(cfg.listen, "0.0.0.0:50051");
        assert_eq!(cfg.dir, PathBuf::from("/tmp"));
        assert!(cfg.allow_non_loopback);
        assert!(cfg.fast_clone);
    }

    #[test]
    fn parse_args_handles_fast_clone_flags() {
        let off_eq = parse_args(
            ["--dir", "/tmp", "--fast-clone=false"]
                .into_iter()
                .map(String::from),
        )
        .unwrap()
        .unwrap();
        assert!(!off_eq.fast_clone);

        let off_no = parse_args(
            ["--dir", "/tmp", "--no-fast-clone"]
                .into_iter()
                .map(String::from),
        )
        .unwrap()
        .unwrap();
        assert!(!off_no.fast_clone);

        let on = parse_args(
            ["--dir", "/tmp", "--fast-clone", "true"]
                .into_iter()
                .map(String::from),
        )
        .unwrap()
        .unwrap();
        assert!(on.fast_clone);
    }
}
