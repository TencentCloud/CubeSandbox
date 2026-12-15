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

//! Synchronous `/dev/ublk-control` client backed by a tiny SQE128 `io_uring`.
//!
//! Each `UblkControl` instance is independent so concurrent attach, detach, and
//! parallel `USER_RECOVERY` workers do not serialize on one control ring.

use std::fs::OpenOptions;
use std::io;
use std::mem::size_of;
use std::os::fd::{AsRawFd, OwnedFd};

use io_uring::{opcode, squeue, types, IoUring};

use super::uapi::{
    ctrl_cmd_bytes, UblkCtrlCmd, UblkCtrlDevInfo, UblkParams, UBLK_CONTROL_DEV, UBLK_U_CMD_ADD_DEV,
    UBLK_U_CMD_DEL_DEV, UBLK_U_CMD_END_USER_RECOVERY, UBLK_U_CMD_GET_DEV_INFO,
    UBLK_U_CMD_GET_FEATURES, UBLK_U_CMD_SET_PARAMS, UBLK_U_CMD_START_DEV,
    UBLK_U_CMD_START_USER_RECOVERY, UBLK_U_CMD_STOP_DEV,
};

pub struct UblkControl {
    fd: OwnedFd,
    ring: IoUring<squeue::Entry128>,
}

impl UblkControl {
    pub fn open() -> io::Result<Self> {
        let file = OpenOptions::new()
            .read(true)
            .write(true)
            .open(UBLK_CONTROL_DEV)?;
        let ring = IoUring::<squeue::Entry128>::builder().build(4)?;
        Ok(Self {
            fd: file.into(),
            ring,
        })
    }

    fn exec(&mut self, cmd_op: u32, cmd: UblkCtrlCmd) -> io::Result<i32> {
        let sqe = opcode::UringCmd80::new(types::Fd(self.fd.as_raw_fd()), cmd_op)
            .cmd(ctrl_cmd_bytes(&cmd))
            .build()
            .user_data(1);
        // SAFETY: Any buffer referenced by `cmd.addr` remains live and pinned on the
        // caller's stack until the single CQE completes below.
        unsafe {
            self.ring
                .submission()
                .push(&sqe)
                .map_err(|_| io::Error::other("ublk control submission queue full"))?;
        }
        loop {
            match self.ring.submit_and_wait(1) {
                Ok(_) => break,
                Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
                Err(err) => return Err(err),
            }
        }
        let cqe = loop {
            if let Some(cqe) = self.ring.completion().next() {
                break cqe;
            }
            match self.ring.submit_and_wait(1) {
                Ok(_) => {}
                Err(err) if err.kind() == io::ErrorKind::Interrupted => continue,
                Err(err) => return Err(err),
            }
        };
        let res = cqe.result();
        if res < 0 {
            Err(io::Error::from_raw_os_error(-res))
        } else {
            Ok(res)
        }
    }

    pub fn get_features(&mut self) -> io::Result<u64> {
        let mut features: u64 = 0;
        let cmd = UblkCtrlCmd {
            dev_id: u32::MAX,
            queue_id: u16::MAX,
            len: size_of::<u64>() as u16,
            addr: (&mut features as *mut u64) as u64,
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_GET_FEATURES, cmd)?;
        Ok(features)
    }

    pub fn get_dev_info(&mut self, dev_id: u32) -> io::Result<UblkCtrlDevInfo> {
        let mut info = UblkCtrlDevInfo::default();
        let cmd = UblkCtrlCmd {
            dev_id,
            queue_id: u16::MAX,
            len: size_of::<UblkCtrlDevInfo>() as u16,
            addr: (&mut info as *mut UblkCtrlDevInfo) as u64,
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_GET_DEV_INFO, cmd)?;
        Ok(info)
    }

    pub fn add_dev(&mut self, info: &mut UblkCtrlDevInfo) -> io::Result<()> {
        let cmd = UblkCtrlCmd {
            dev_id: info.dev_id,
            queue_id: u16::MAX,
            len: size_of::<UblkCtrlDevInfo>() as u16,
            addr: (info as *mut UblkCtrlDevInfo) as u64,
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_ADD_DEV, cmd)?;
        Ok(())
    }

    pub fn set_params(&mut self, dev_id: u32, params: &mut UblkParams) -> io::Result<()> {
        params.len = size_of::<UblkParams>() as u32;
        let cmd = UblkCtrlCmd {
            dev_id,
            queue_id: u16::MAX,
            len: size_of::<UblkParams>() as u16,
            addr: (params as *mut UblkParams) as u64,
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_SET_PARAMS, cmd)?;
        Ok(())
    }

    pub fn start_dev(&mut self, dev_id: u32, pid: i32) -> io::Result<()> {
        let cmd = UblkCtrlCmd {
            dev_id,
            queue_id: u16::MAX,
            data: [pid as u64],
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_START_DEV, cmd)?;
        Ok(())
    }

    pub fn stop_dev(&mut self, dev_id: u32) -> io::Result<()> {
        let cmd = UblkCtrlCmd {
            dev_id,
            queue_id: u16::MAX,
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_STOP_DEV, cmd)?;
        Ok(())
    }

    pub fn del_dev(&mut self, dev_id: u32) -> io::Result<()> {
        let cmd = UblkCtrlCmd {
            dev_id,
            queue_id: u16::MAX,
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_DEL_DEV, cmd)?;
        Ok(())
    }

    pub fn start_user_recovery(&mut self, dev_id: u32) -> io::Result<()> {
        let cmd = UblkCtrlCmd {
            dev_id,
            queue_id: u16::MAX,
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_START_USER_RECOVERY, cmd)?;
        Ok(())
    }

    pub fn end_user_recovery(&mut self, dev_id: u32, pid: i32) -> io::Result<()> {
        let cmd = UblkCtrlCmd {
            dev_id,
            queue_id: u16::MAX,
            data: [pid as u64],
            ..Default::default()
        };
        self.exec(UBLK_U_CMD_END_USER_RECOVERY, cmd)?;
        Ok(())
    }
}
