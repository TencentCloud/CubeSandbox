"""Use on the trusted SDK client, never inside the sandbox."""

import json
import re
import secrets
import time
from dataclasses import dataclass, field

from .vault import HOST

PACKAGE_HOSTS = (
    "registry.npmjs.org",
    "registry.yarnpkg.com",
    "pypi.org",
    "files.pythonhosted.org",
    "proxy.golang.org",
    "sum.golang.org",
    "crates.io",
    "index.crates.io",
    "static.crates.io",
    "repo.maven.apache.org",
    "rubygems.org",
    "deb.debian.org",
    "security.debian.org",
    "archive.ubuntu.com",
    "security.ubuntu.com",
    "dl-cdn.alpinelinux.org",
)


@dataclass
class Session:
    workspace: str
    environment_variable: dict[str, str] = field(default_factory=dict)
    github_repository: str | None = None
    allow_package_managers: bool = False
    generation: str = field(default_factory=lambda: secrets.token_hex(16), init=False)
    envs: dict[str, str] = field(init=False, repr=False)

    def __post_init__(self):
        if any(
            not re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]*", name) for name in self.environment_variable
        ):
            raise ValueError("invalid environment variable")
        self.envs = {name: "cube_ph_" + secrets.token_hex(32) for name in self.environment_variable}

    def network(self, hosts, denied=()):
        rules = []

        def add(host, allow):
            if host != "*" and not HOST.fullmatch(host.removeprefix("*.")):
                raise ValueError("invalid host")
            rules.append(
                {
                    "name": f"broker-{self.generation}-{len(rules)}",
                    "match": {"host": host, "port": 443, "scheme": "https"},
                    "action": {"allow": allow},
                }
            )

        for host in denied:
            add(host, False)
        for host in dict.fromkeys(
            [*hosts, *(PACKAGE_HOSTS if self.allow_package_managers else ())]
        ):
            add(host, True)
        return {"rules": rules}

    def bind(self, vault, sandbox, ttl):
        bindings = {self.envs[key]: name for key, name in self.environment_variable.items()}
        if self.github_repository:
            bindings["git"] = self.github_repository
        with vault.transaction() as db:
            for name in bindings.values():
                if not db.execute(
                    "SELECT 1 FROM credentials WHERE workspace=? AND name=? AND blob IS NOT NULL",
                    (self.workspace, name),
                ).fetchone():
                    raise ValueError("unknown credential")
            db.execute(
                "INSERT INTO sessions(sandbox,generation,workspace,bindings,expires) VALUES (?,?,?,?,?)",
                (
                    sandbox,
                    self.generation,
                    self.workspace,
                    json.dumps(bindings),
                    int(time.time()) + ttl,
                ),
            )

    def create(self, vault, hosts, *, denied=(), ttl=300, **options):
        from cubesandbox import Sandbox

        sandbox = Sandbox.create(
            envs=self.envs,
            network=self.network(hosts, denied),
            allow_internet_access=False,
            **options,
        )
        try:
            self.bind(vault, sandbox.sandbox_id, ttl)
        except Exception:
            sandbox.kill()
            raise
        return sandbox

    def checkout(self, sandbox, repo):
        if not self.github_repository or not re.fullmatch(r"[\w-]+/[\w.-]+", repo):
            raise ValueError("invalid repository")
        return sandbox.commands.run(
            f"git -c credential.helper= -c http.followRedirects=false clone -- https://github.com/{repo}.git"
        )

    def fence(self, vault, sandbox):
        """Call before snapshot, rollback or shutdown. Never copy this binding."""
        vault.close(sandbox.sandbox_id, self.generation)

    def snapshot(self, vault, sandbox, **options):
        self.fence(vault, sandbox)
        return sandbox.create_snapshot(**options)

    def restore(self, vault, snapshot_id, hosts, **options):
        from dataclasses import replace

        fresh = replace(self)
        return fresh, fresh.create(vault, hosts, template=snapshot_id, **options)
