# Platform Global Egress Policy E2E

End-to-end tests for the platform global egress policy across CubeOps API, `cubeopscli`, OpsAgent, Cubelet hot-reload, and the dataplane.

## Test Files

- `test_framework.py` — Local unit tests for the test client (no cluster required).
- `test_policy_api.py` — CubeOps GET/PUT API, `enabled` toggle, validation, optimistic revision CAS (`409`), and pull-based convergence.
- `test_cli.py` — `cubeopscli cluster global-egress get|set` subcommands and safety guards.
- `test_dataplane.py` — Live sandbox traffic checks (global deny precedence, hot-reload exemptions, `enabled=false` map clearing, active TCP revocation, default DNS).

## Requirements

- Running cluster with CubeOps (`:3010`) and CubeAPI (`:3000`).
- `CUBE_TEMPLATE_ID` pointing to a READY sandbox template (for `test_dataplane.py`).
- `cubeopscli` on `PATH` (for `test_cli.py`).
- Every mutating live test snapshots and restores the cluster's global egress
  policy in teardown, **do not run in parallel (`-n`) against the same cluster**.

## Run

Hermetic checks only:

```bash
cd tests/e2e/global_egress
python3 -m pytest
```

Full live E2E suite:

```bash
cd tests/e2e/global_egress
CUBEOPS_URL=http://127.0.0.1:3010 \
CUBE_API_URL=http://127.0.0.1:3000 \
CUBE_TEMPLATE_ID=tpl-xxxxxxxxxxxxxxxxxxxxxxxx \
python3 -m pytest --run-e2e
```

> Note: `tests/e2e/sdk_compat` does not modify cluster-wide global egress policy. If global egress enforcement is enabled on the target cluster, pre-configure any required `allow_out` exemptions before running network-dependent `sdk_compat` tests.
