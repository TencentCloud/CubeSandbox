// Copyright (c) 2024 Tencent Inc.
// SPDX-License-Identifier: Apache-2.0
//

use serde::{Deserialize, Serialize};
pub const ANNO_NET: &str = "cube.net";
pub const CH_NET_ID: &str = "tap-0";

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Net {
    pub interfaces: Vec<Interface>,
    pub routes: Vec<Route>,
    pub arps: Vec<Arp>,
}

impl Net {
    pub fn get_pb_interfaces(&self) -> Vec<protoc::types::Interface> {
        let mut nets = Vec::new();
        for net in self.interfaces.iter() {
            let mut ips: Vec<protoc::types::IPAddress> = Vec::new();

            if net.ips.len() == 0 {
                // 待废弃（等cubelet发完turbocfs的功能之后，net的标记为deprecated的字段就可以删除了）
                let mut family = protoc::types::IPFamily::v4;
                if family as u32 != net.family {
                    family = protoc::types::IPFamily::v6;
                }
                let ip = protoc::types::IPAddress {
                    family,
                    address: net.ip.clone(),
                    mask: net.mask.to_string(),
                    ..Default::default()
                };

                ips.push(ip);
            } else {
                ips = Vec::with_capacity(net.ips.len());
                for ip in net.ips.iter() {
                    ips.push(ip.into());
                }
            }

            let n = protoc::types::Interface {
                name: net.guest_name.clone(),
                mtu: net.mtu as u64,
                hwAddr: net.mac.clone(),
                IPAddresses: ips.into(),
                ..Default::default()
            };

            nets.push(n);
        }
        nets
    }
    /*
           Dest:    r.Dest,
           Gateway: r.Gateway,
           Device:  r.Device,
           Source:  r.Source,
           Scope:   uint32(r.Scope),
           Family:  pbTypes.IPFamily(r.Family),
    */
    pub fn get_pb_routes(&self) -> Vec<protoc::types::Route> {
        let mut routes = Vec::new();
        for route in self.routes.iter() {
            let mut family = protoc::types::IPFamily::v4;
            if family as u32 != route.family {
                family = protoc::types::IPFamily::v6;
            }
            let r = protoc::types::Route {
                dest: route.dest.clone(),
                gateway: route.gateway.clone(),
                device: route.device.clone(),
                source: route.source.clone(),
                scope: route.scope,
                onlink: route.onlink,
                family,
                ..Default::default()
            };
            routes.push(r);
        }
        routes
    }

    pub fn get_pb_arps(&self) -> Vec<protoc::types::ARPNeighbor> {
        let mut arps = Vec::new();
        for arp in self.arps.iter() {
            let addr = protoc::types::IPAddress {
                address: arp.dest_ip.clone(),
                ..Default::default()
            };
            let a = protoc::types::ARPNeighbor {
                toIPAddress: Some(addr).into(),
                device: arp.device.clone(),
                lladdr: arp.ll_addr.clone(),
                flags: arp.flags as i32,
                state: arp.state as i32,
                ..Default::default()
            };
            arps.push(a);
        }
        arps
    }
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct Interface {
    /*
    type Interface struct {
        GuestBdf           string
    }

     */
    pub name: Option<String>,
    pub guest_name: String,
    pub mac: String,
    pub mtu: u32,
    //#[deprecated = "ip字段是一个过时的字段，仅当ips字段为空时，才使用这个字段的值。"]
    pub ip: String,
    //#[deprecated = "family字段是一个过时的字段，仅当ips字段为空时，才使用这个字段的值。"]
    pub family: u32,
    //#[deprecated = " mask字段是一个过时的字段，仅当ips字段为空时，才使用这个字段的值。"]
    pub mask: u32,
    #[serde(default)]
    pub ips: Vec<MVMIp>,
    pub qos: Option<NetQos>,
}

#[derive(Clone, Debug, Default, Serialize, Deserialize)]
pub struct MVMIp {
    pub ip: String,
    pub family: u32,
    pub mask: u32,
}

impl Into<protoc::types::IPAddress> for &MVMIp {
    fn into(self) -> protoc::types::IPAddress {
        let mut family = protoc::types::IPFamily::v4;
        if family as u32 != self.family {
            family = protoc::types::IPFamily::v6;
        }
        let ip = protoc::types::IPAddress {
            family,
            address: self.ip.clone(),
            mask: self.mask.to_string(),
            ..Default::default()
        };

        ip
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct Route {
    pub family: u32,
    pub dest: String,
    pub gateway: String,
    pub source: String,
    pub device: String,
    pub scope: u32,
    #[serde(default)]
    pub onlink: bool,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct Arp {
    pub dest_ip: String,
    pub device: String,
    pub ll_addr: String,
    pub state: u32,
    pub flags: u32,
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct NetQos {
    pub bw_size: u64,
    pub bw_one_time_burst: u64,
    pub bw_refill_time: u64,
    pub ops_size: u64,
    pub ops_one_time_burst: u64,
    pub ops_refill_time: u64,
}

#[cfg(test)]
mod tests {
    use super::*;
    use protoc::types::IPFamily;

    fn iface(family: u32) -> Interface {
        Interface {
            name: Some("tap0".into()),
            guest_name: "cube0".into(),
            mac: "02:42:ac:11:00:02".into(),
            mtu: 1500,
            ip: "10.0.0.2".into(),
            family,
            mask: 24,
            ips: vec![],
            qos: None,
        }
    }

    fn net(interfaces: Vec<Interface>) -> Net {
        Net {
            interfaces,
            routes: vec![],
            arps: vec![],
        }
    }

    #[test]
    fn legacy_single_ip_maps_to_v4_interface() {
        let pb = net(vec![iface(0)]).get_pb_interfaces();
        assert_eq!(pb.len(), 1);
        let n = &pb[0];
        assert_eq!(n.name, "cube0");
        assert_eq!(n.mtu, 1500);
        assert_eq!(n.hwAddr, "02:42:ac:11:00:02");
        let ips = n.IPAddresses.as_ref();
        assert_eq!(ips.len(), 1);
        assert_eq!(ips[0].family, IPFamily::v4);
        assert_eq!(ips[0].address, "10.0.0.2");
        assert_eq!(ips[0].mask, "24");
    }

    #[test]
    fn legacy_family_other_than_v4_maps_to_v6() {
        let ips = net(vec![iface(1)]).get_pb_interfaces()[0]
            .IPAddresses
            .as_ref()
            .to_vec();
        assert_eq!(ips.len(), 1);
        assert_eq!(ips[0].family, IPFamily::v6);
    }

    #[test]
    fn ips_list_takes_precedence_over_legacy_fields() {
        let mut i = iface(0);
        i.ips = vec![
            MVMIp {
                ip: "192.168.1.2".into(),
                family: 0,
                mask: 16,
            },
            MVMIp {
                ip: "fd00::2".into(),
                family: 1,
                mask: 64,
            },
        ];
        let ips = net(vec![i]).get_pb_interfaces()[0]
            .IPAddresses
            .as_ref()
            .to_vec();
        assert_eq!(ips.len(), 2);
        assert_eq!(ips[0].family, IPFamily::v4);
        assert_eq!(ips[0].address, "192.168.1.2");
        assert_eq!(ips[0].mask, "16");
        assert_eq!(ips[1].family, IPFamily::v6);
        assert_eq!(ips[1].address, "fd00::2");
        assert_eq!(ips[1].mask, "64");
    }

    fn route(family: u32) -> Route {
        Route {
            family,
            dest: "10.0.2.0/24".into(),
            gateway: "10.0.2.1".into(),
            source: "10.0.0.2".into(),
            device: "tap-0".into(),
            scope: 253,
            onlink: true,
        }
    }

    #[test]
    fn routes_pass_through_fields_and_map_family() {
        let mut n = net(vec![]);
        n.routes = vec![route(0), route(1)];
        let rts = n.get_pb_routes();
        assert_eq!(rts.len(), 2);
        assert_eq!(rts[0].family, IPFamily::v4);
        assert_eq!(rts[1].family, IPFamily::v6);
        assert_eq!(rts[0].dest, "10.0.2.0/24");
        assert_eq!(rts[0].gateway, "10.0.2.1");
        assert_eq!(rts[0].source, "10.0.0.2");
        assert_eq!(rts[0].device, "tap-0");
        assert_eq!(rts[0].scope, 253);
        assert!(rts[0].onlink);
    }

    fn arp() -> Arp {
        Arp {
            dest_ip: "10.0.2.1".into(),
            device: "tap-0".into(),
            ll_addr: "02:42:ac:11:00:01".into(),
            state: 2,
            flags: 0,
        }
    }

    #[test]
    fn arps_pass_through_fields() {
        let mut n = net(vec![]);
        n.arps = vec![arp()];
        let arps = n.get_pb_arps();
        assert_eq!(arps.len(), 1);
        let a = &arps[0];
        assert_eq!(a.device, "tap-0");
        assert_eq!(a.lladdr, "02:42:ac:11:00:01");
        assert_eq!(a.state, 2);
        assert_eq!(a.flags, 0);
        let ip = a.toIPAddress.as_ref().map(|x| &x.address);
        assert_eq!(ip, Some(&"10.0.2.1".to_string()));
    }
}
