// Copyright (c) 2020 Intel Corporation. All rights reserved.
//
// SPDX-License-Identifier: Apache-2.0 AND BSD-3-Clause

use super::{vnet_hdr_len, MacAddr, Tap, TapError};
use std::net::Ipv4Addr;
use std::path::Path;
use std::{fs, io};
use thiserror::Error;

#[derive(Error, Debug)]
pub enum Error {
    #[error("Failed to convert an hexadecimal string into an integer: {0}")]
    ConvertHexStringToInt(std::num::ParseIntError),
    #[error("Error related to the multiqueue support (no support TAP side)")]
    MultiQueueNoTapSupport,
    #[error("Error related to the multiqueue support (no support device side)")]
    MultiQueueNoDeviceSupport,
    #[error("Failed to read the TAP flags from sysfs: {0}")]
    ReadSysfsTunFlags(io::Error),
    #[error("Open tap device failed: {0}")]
    TapOpen(TapError),
    #[error("Setting tap IP failed: {0}")]
    TapSetIp(TapError),
    #[error("Setting tap netmask failed: {0}")]
    TapSetNetmask(TapError),
    #[error("Setting MAC address failed: {0}")]
    TapSetMac(TapError),
    #[error("Getting MAC address failed: {0}")]
    TapGetMac(TapError),
    #[error("Setting vnet header size failed: {0}")]
    TapSetVnetHdrSize(TapError),
    #[error("Setting MTU failed: {0}")]
    TapSetMtu(TapError),
    #[error("Enabling tap interface failed: {0}")]
    TapEnable(TapError),
}

type Result<T> = std::result::Result<T, Error>;

fn check_mq_support(if_name: &Option<&str>, queue_pairs: usize) -> Result<()> {
    if let Some(tap_name) = if_name {
        let mq = queue_pairs > 1;
        let path = format!("/sys/class/net/{}/tun_flags", tap_name);
        // interface does not exist, check is not required
        if !Path::new(&path).exists() {
            return Ok(());
        }
        let tun_flags_str = fs::read_to_string(path).map_err(Error::ReadSysfsTunFlags)?;
        let tun_flags = u32::from_str_radix(tun_flags_str.trim().trim_start_matches("0x"), 16)
            .map_err(Error::ConvertHexStringToInt)?;
        if (tun_flags & net_gen::IFF_MULTI_QUEUE != 0) && !mq {
            return Err(Error::MultiQueueNoDeviceSupport);
        } else if (tun_flags & net_gen::IFF_MULTI_QUEUE == 0) && mq {
            return Err(Error::MultiQueueNoTapSupport);
        }
    }
    Ok(())
}

/// Standalone VMMs and tests have no tap_provider socket; a serving provider
/// that rejects or ignores a request must fail closed.
fn should_fallback_to_open_named(err: &TapError) -> bool {
    matches!(err, TapError::OpenTunConnect(e) if e.kind() == io::ErrorKind::NotFound)
}

/// Create a new virtio network device with the given IP address and
/// netmask.
pub fn open_tap(
    if_name: Option<&str>,
    ip_addr: Option<Ipv4Addr>,
    netmask: Option<Ipv4Addr>,
    host_mac: &mut Option<MacAddr>,
    mtu: Option<u16>,
    num_rx_q: usize,
    flags: Option<i32>,
    sandbox_id: Option<String>,
) -> Result<Vec<Tap>> {
    let mut taps: Vec<Tap> = Vec::new();
    let mut ifname: String = String::new();
    let vnet_hdr_size = vnet_hdr_len() as i32;
    // Check if the given interface exists before we create it.
    let tap_existed = if_name.map_or(false, |n| {
        Path::new(&format!("/sys/class/net/{n}")).exists()
    });

    // Only single-queue TAPs are handed off by Cubelet's tap_provider.
    if num_rx_q == 1 {
        if let Some(name) = if_name {
            if let Some(sandbox_id) = sandbox_id {
                match Tap::lookup_from_pool(name, sandbox_id.clone()) {
                    Ok(tap) => {
                        taps.push(tap);
                        info!("Fast request tap success");
                        return Ok(taps);
                    }
                    Err(e) if should_fallback_to_open_named(&e) => {
                        info!(
                            "Tap pool socket unavailable ({}), falling back to direct open for tap {}",
                            e, name
                        );
                    }
                    Err(e) => {
                        error!(
                            "Tap pool handoff failed for sandbox_id={} tap={}: {}; refusing fallback to open_named",
                            sandbox_id, name, e
                        );
                        return Err(Error::TapOpen(e));
                    }
                }
            }
        }
    }

    // In case the tap interface already exists, check if the number of
    // queues is appropriate. The tap might not support multiqueue while
    // the number of queues indicates the user expects multiple queues, or
    // on the contrary, the tap might support multiqueue while the number
    // of queues indicates the user doesn't expect multiple queues.
    check_mq_support(&if_name, num_rx_q)?;

    for i in 0..num_rx_q {
        let tap: Tap;
        if i == 0 {
            tap = match if_name {
                Some(name) => Tap::open_named(name, num_rx_q, flags).map_err(Error::TapOpen)?,
                None => Tap::new(num_rx_q).map_err(Error::TapOpen)?,
            };
            // Don't overwrite ip configuration of existing interfaces:
            if !tap_existed {
                if let Some(ip) = ip_addr {
                    tap.set_ip_addr(ip).map_err(Error::TapSetIp)?;
                }
                if let Some(mask) = netmask {
                    tap.set_netmask(mask).map_err(Error::TapSetNetmask)?;
                }
            } else {
                warn!(
                    "Tap {} already exists. IP configuration will not be overwritten.",
                    if_name.unwrap_or_default()
                );
            }
            if let Some(mac) = host_mac {
                tap.set_mac_addr(*mac).map_err(Error::TapSetMac)?
            } else {
                *host_mac = Some(tap.get_mac_addr().map_err(Error::TapGetMac)?)
            }
            if let Some(mtu) = mtu {
                tap.set_mtu(mtu as i32).map_err(Error::TapSetMtu)?;
            }
            tap.enable().map_err(Error::TapEnable)?;

            tap.set_vnet_hdr_size(vnet_hdr_size)
                .map_err(Error::TapSetVnetHdrSize)?;

            ifname = String::from_utf8(tap.get_if_name()).unwrap();
        } else {
            tap = Tap::open_named(ifname.as_str(), num_rx_q, flags).map_err(Error::TapOpen)?;

            tap.set_vnet_hdr_size(vnet_hdr_size)
                .map_err(Error::TapSetVnetHdrSize)?;
        }
        taps.push(tap);
    }
    Ok(taps)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::{Read, Write};
    use std::os::unix::net::UnixListener;
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicUsize, Ordering};
    use std::sync::Mutex;
    use std::thread;

    static ENV_LOCK: Mutex<()> = Mutex::new(());
    static SOCK_SEQ: AtomicUsize = AtomicUsize::new(0);

    fn with_tap_serv_path<T>(path: &Path, f: impl FnOnce() -> T) -> T {
        let _guard = ENV_LOCK.lock().unwrap_or_else(|e| e.into_inner());
        let old = std::env::var_os("CUBE_TAP_SERV_PATH");
        std::env::set_var("CUBE_TAP_SERV_PATH", path);
        let out = f();
        match old {
            Some(v) => std::env::set_var("CUBE_TAP_SERV_PATH", v),
            None => std::env::remove_var("CUBE_TAP_SERV_PATH"),
        }
        out
    }

    fn mock_provider(response: Option<&'static [u8]>) -> (PathBuf, thread::JoinHandle<()>) {
        let seq = SOCK_SEQ.fetch_add(1, Ordering::SeqCst);
        let path =
            std::env::temp_dir().join(format!("cube-tap-ut-{}-{}.sock", std::process::id(), seq));
        let _ = std::fs::remove_file(&path);
        let listener = UnixListener::bind(&path).unwrap();
        let handle = thread::spawn(move || {
            if let Ok((mut stream, _)) = listener.accept() {
                let mut buf = [0u8; 512];
                let _ = stream.read(&mut buf);
                if let Some(body) = response {
                    let _ = stream.write_all(body);
                }
            }
        });
        (path, handle)
    }

    #[test]
    fn open_tap_fails_closed_on_tap_pool_denied_or_empty_response() {
        let cases: [(Option<&'static [u8]>, Option<&str>); 2] = [
            (
                Some(br#"{"errCode":"1002","errMsg":"Device cannot be found by current name"}"#),
                Some("1002"),
            ),
            (None, None),
        ];
        for (response, expected_code) in cases {
            let (path, handle) = mock_provider(response);
            let mut host_mac: Option<MacAddr> = None;
            let err = with_tap_serv_path(&path, || {
                open_tap(
                    Some("tap-ut"),
                    None,
                    None,
                    &mut host_mac,
                    None,
                    1,
                    None,
                    Some("sb-1".to_string()),
                )
            })
            .unwrap_err();
            handle.join().unwrap();
            let _ = std::fs::remove_file(&path);
            match (err, expected_code) {
                (Error::TapOpen(TapError::TapPoolDenied { err_code, .. }), Some(code)) => {
                    assert_eq!(err_code, code)
                }
                (Error::TapOpen(TapError::TapPoolNoResponse { .. }), None) => {}
                (other, _) => panic!("unexpected error: {other:?}"),
            }
        }
    }

    #[test]
    fn missing_tap_pool_socket_allows_direct_open_fallback() {
        let path = std::env::temp_dir().join(format!(
            "cube-tap-missing-{}-{}.sock",
            std::process::id(),
            SOCK_SEQ.fetch_add(1, Ordering::SeqCst)
        ));
        let _ = std::fs::remove_file(&path);
        let err = with_tap_serv_path(&path, || {
            Tap::lookup_from_pool("tap-ut", "sb-1".to_string())
        })
        .unwrap_err();
        assert!(
            should_fallback_to_open_named(&err),
            "unexpected error: {err:?}"
        );
        let denied = TapError::TapPoolDenied {
            if_name: "tap-ut".to_string(),
            sandbox_id: "sb-1".to_string(),
            err_code: "1002".to_string(),
            err_msg: "denied".to_string(),
        };
        assert!(!should_fallback_to_open_named(&denied));
        assert!(!should_fallback_to_open_named(
            &TapError::TapPoolNoResponse {
                if_name: "tap-ut".to_string(),
                sandbox_id: "sb-1".to_string(),
            }
        ));
    }
}
