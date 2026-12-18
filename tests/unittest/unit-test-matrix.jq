# Matrix expansion for Unit Test Check.
# Consumes one component name per line and emits the arch/variant test matrix.
# Component names come from `tests/unittest/select-components.sh --all`.
split("\n")[:-1]
| map({
    component: .,
    display_name: (
      if . == "CubeAPI" then "CubeAPI"
      elif . == "CubeOps" then "CubeOps"
      elif . == "OpsAgent" then "OpsAgent"
      elif . == "CubeProxy" then "CubeProxy"
      elif . == "CubeMaster" then "CubeMaster"
      elif . == "CubeTemplateCenter" then "CubeTemplateCenter"
      elif . == "CubeShim" then "CubeShim"
      elif . == "cubecow" then "CubeCow"
      elif . == "cubelog" then "CubeLog"
      elif . == "cubedb" then "CubeDB"
      elif . == "blobstore" then "Blobstore"
      elif . == "redisx" then "Redis Cluster"
      elif . == "kernelcmdline" then "Kernel Cmdline"
      elif . == "globalegress" then "Global Egress"
      elif . == "cubelet" then "Cubelet"
      elif . == "cubevs" then "CubeVS"
      elif . == "sandboxrestart" then "Sandbox Restart"
      elif . == "snapshotmode" then "Snapshot Mode"
      elif . == "telemetry" then "Telemetry"
      elif . == "agent" then "Agent"
      elif . == "hypervisor" then "Hypervisor"
      elif . == "volume-s3" then "S3 Volume Plugin"
      elif . == "volume-nfs" then "NFS Volume Plugin"
      elif . == "volume-cos-rpc" then "COS RPC Volume Plugin"
      elif . == "volume-juicefs" then "JuiceFS Volume Controller"
      elif . == "proto" then "Proto"
      elif . == "cubebench" then "CubeBench"
      elif . == "cubeegress" then "CubeEgress"
      else error("unsupported component: " + .)
      end
    ),
    make_target: (
      if . == "CubeAPI" then "cube-api-test"
      elif . == "CubeOps" then "cubeops-test"
      elif . == "OpsAgent" then "ops-agent-test"
      elif . == "CubeProxy" then "cube-proxy-test"
      elif . == "CubeMaster" then "cubemaster-test"
      elif . == "CubeTemplateCenter" then "cubetemplatecenter-test"
      elif . == "CubeShim" then "shim-test"
      elif . == "cubecow" then "cubecow-test-native"
      elif . == "cubelog" then "cubelog-test"
      elif . == "cubedb" then "cubedb-test"
      elif . == "blobstore" then "blobstore-test"
      elif . == "redisx" then "redisx-test"
      elif . == "kernelcmdline" then "kernelcmdline-test"
      elif . == "globalegress" then "globalegress-test"
      elif . == "cubelet" then "cubelet-test"
      elif . == "cubevs" then "cubevs-test"
      elif . == "sandboxrestart" then "sandboxrestart-test"
      elif . == "snapshotmode" then "snapshotmode-test"
      elif . == "telemetry" then "telemetry-test"
      elif . == "agent" then "agent-test"
      elif . == "hypervisor" then "hypervisor-test"
      elif . == "volume-s3" then "cube-volume-s3-test"
      elif . == "volume-nfs" then "cube-volume-nfs-test"
      elif . == "volume-cos-rpc" then "cube-volume-cos-rpc-test"
      elif . == "volume-juicefs" then "cube-volume-juicefs-controller-test"
      elif . == "proto" then "proto-test"
      elif . == "cubebench" then "cubebench-test"
      elif . == "cubeegress" then "cubeegress-test"
      else error("unsupported component: " + .)
      end
    ),
    requires_builder: (. != "CubeProxy" and . != "cubelog" and . != "cubedb" and . != "blobstore" and . != "redisx" and . != "kernelcmdline" and . != "globalegress" and . != "proto" and . != "cubebench" and . != "cubeegress" and . != "sandboxrestart" and . != "snapshotmode" and . != "telemetry"),
    run_mode: "root_make"
  })
| [
    .[] as $component
    | if $component.component == "CubeMaster" then
        $component,
          ($component + {
            display_name: "CubeMaster Race",
            make_target: "test-race",
            run_mode: "cubemaster_builder"
          }),
          ($component + {
            display_name: "CubeMaster Docker",
            make_target: "test-docker",
            requires_builder: false,
            run_mode: "cubemaster_host"
          })
      elif $component.component == "CubeTemplateCenter" then
        $component,
          ($component + {
            display_name: "CubeTemplateCenter Docker",
            make_target: "test-docker",
            requires_builder: false,
            run_mode: "cubetemplatecenter_host"
          }),
          ($component + {
            display_name: "CubeTemplateCenter LayerStream",
            make_target: "test-layerstream",
            requires_builder: false,
            run_mode: "cubetemplatecenter_host"
          })
      elif $component.component == "cubelet" then
        $component,
          ($component + {
            display_name: "Cubelet Admission Race",
            make_target: "cubelet-admission-race-test"
          }),
          ($component + {
            display_name: "Cubelet Mount",
            make_target: "cubelet-mount-test"
          })
      else
        $component
      end
  ]
| [
    .[] as $component
    | ["amd64", "arm64"][] as $arch
    | $component + {
          arch: $arch,
          runner: (if $arch == "amd64" then "ubuntu-latest" else "ubuntu-24.04-arm" end),
          display_name: ($component.display_name + " (" + $arch + ")")
        }
  ]
