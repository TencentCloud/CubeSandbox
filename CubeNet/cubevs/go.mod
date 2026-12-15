module github.com/tencentcloud/CubeSandbox/CubeNet/cubevs

go 1.24.8

require (
	github.com/cilium/ebpf v0.17.3
	github.com/florianl/go-tc v0.4.1
	github.com/miekg/dns v1.1.62
	github.com/tencentcloud/CubeSandbox/pkgs/globalegress v0.0.0
	golang.org/x/sys v0.38.0
)

replace github.com/tencentcloud/CubeSandbox/pkgs/globalegress => ../../pkgs/globalegress

require (
	github.com/google/go-cmp v0.6.0 // indirect
	github.com/josharian/native v1.1.0 // indirect
	github.com/jsimonetti/rtnetlink v1.2.3 // indirect
	github.com/mdlayher/netlink v1.7.2 // indirect
	github.com/mdlayher/socket v0.4.1 // indirect
	golang.org/x/mod v0.18.0 // indirect
	golang.org/x/net v0.38.0 // indirect
	golang.org/x/sync v0.7.0 // indirect
	golang.org/x/tools v0.22.0 // indirect
)
