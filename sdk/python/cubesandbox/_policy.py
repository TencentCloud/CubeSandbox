# Copyright (c) 2026 Tencent Inc.
# SPDX-License-Identifier: Apache-2.0
"""
L7 egress policy types — host/path/SNI matching, audit, credential injection.

These dataclasses are pure data holders on the SDK side; matching and
evaluation happen server-side.

Wire format: ``to_wire()`` on each type emits the camelCase JSON shape that
nests under ``network.rules`` in the POST /sandboxes payload.
"""

from __future__ import annotations

from dataclasses import dataclass
from typing import Any, Dict, List, Literal, Optional


Scheme = Literal["http", "https"]

Method = Literal[
    "GET", "HEAD", "POST", "PUT", "PATCH",
    "DELETE", "OPTIONS", "CONNECT", "TRACE",
]

AuditLevel = Literal["full", "metadata", "none"]

# Align with e2b maxNetworkRuleHeaderValueLen. Well under nginx's default
# large_client_header_buffers (8k), so injected headers fit common proxies.
SECRET_MAX_BYTES = 2048


def _validate_inject_secret(secret: Any, field: str) -> None:
    if not isinstance(secret, str):
        return
    if len(secret.encode("utf-8")) > SECRET_MAX_BYTES:
        raise ValueError(f"{field} exceeds {SECRET_MAX_BYTES} bytes")


def _validate_scheme(value: Any, field: str) -> Optional[str]:
    """Normalize *value* (strip + lowercase) and validate against http/https.

    Returns the normalized scheme, or ``None`` when *value* is ``None``.
    Scheme matching is case-insensitive across the stack (Lua
    ``normalize_scheme`` and cubevs both lowercase/strip), so the SDK
    normalizes before the membership check and propagates the clean
    lowercase value downstream.
    """
    if value is None:
        return None
    if not isinstance(value, str):
        raise ValueError(f"{field} must be 'http' or 'https', got {value!r}")
    normalized = value.strip().lower()
    if normalized not in ("http", "https"):
        raise ValueError(f"{field} must be 'http' or 'https', got {value!r}")
    return normalized


def _target_host(target: object) -> str:
    """Strip port/protocol suffixes and /32 for single-address checks."""
    if not isinstance(target, str):
        return ""
    host = target.partition(":")[0].strip()
    if host.startswith("[") and host.endswith("]"):
        host = host[1:-1]
    return host.removesuffix("/32").rstrip(".")


def _is_ipv4(addr: str) -> bool:
    import ipaddress

    try:
        ipaddress.IPv4Address(addr)
        return True
    except ValueError:
        return False


def _valid_match_cidr(target: object) -> bool:
    if not isinstance(target, str) or "/" not in target:
        return True
    addr, _, suffix = target.strip().partition("/")
    return suffix.partition(":")[0] == "32" and _is_ipv4(addr)


def _validate_match_targets(
    scheme: Optional[str],
    port: Optional[int],
    host: Any,
    sni: Any,
    prefix: str,
) -> None:
    host_name, sni_name = _target_host(host), _target_host(sni)
    if host_name == "0.0.0.0" or sni_name == "0.0.0.0":
        raise ValueError(f"{prefix}.host and {prefix}.sni cannot target 0.0.0.0")
    if not _valid_match_cidr(host):
        raise ValueError(f"{prefix}.host only supports single IPv4 /32 CIDRs, not subnets")
    if isinstance(sni, str) and not sni.strip():
        raise ValueError(f"{prefix}.sni must not be empty")
    if isinstance(sni, str) and (":" in sni or "/" in sni or _is_ipv4(sni_name)):
        raise ValueError(
            f"{prefix}.sni must be a domain or wildcard, not an IP address or CIDR (including /32)"
        )
    if isinstance(host, str) and ":" in host:
        name, _, suffix = host.partition(":")
        expected = port if port is not None else {"http": 80, "https": 443}.get(scheme or "")
        if not name or expected is None or suffix != str(expected):
            raise ValueError(
                f"{prefix}.host port requires {prefix}.scheme and must equal "
                f"{prefix}.port or its scheme default"
            )
    if scheme != "http" and _is_ipv4(host_name):
        raise ValueError(f"IPv4 {prefix}.host requires explicit {prefix}.scheme 'http'")
    if scheme == "http" and sni is not None:
        raise ValueError(f"{prefix}.sni cannot be used with {prefix}.scheme 'http'")


@dataclass
class Match:
    """
    Rule match conditions. All fields optional; empty Match matches any request.

    Multi-field semantics: AND across fields, OR within ``method``.
    Comparisons on sni/host/scheme are case-insensitive.
    IPv4 hosts (including /32) require explicit ``scheme="http"``. SNI accepts
    domains and wildcards with ``scheme="https"`` or no scheme, never IPs.

    ``port`` requires ``scheme``. Without ``port``, steering and allow rules use
    HTTP/80 or HTTPS/443 (both if ``scheme`` is omitted). A deny without ``port``
    also matches other ports already steered for that scheme, or all steered
    ports if ``scheme`` is omitted. A ``host:port`` suffix does not replace
    ``port``: it requires ``scheme`` and must equal ``port`` or, if omitted,
    the scheme default.
    All rules and ``allow_out`` domains sharing a port in one sandbox must
    agree on the scheme, even when the hosts differ.

    HTTPS without valid domain SNI is denied by default. It can pass through
    only if no rule covers that HTTPS port and a separate IP grant in
    ``allow_out`` covers the original destination IP and TCP port.
    """
    sni: Optional[str] = None
    host: Optional[str] = None
    method: Optional[List[Method]] = None
    path: Optional[str] = None
    scheme: Optional[Scheme] = None
    port: Optional[int] = None

    def __post_init__(self) -> None:
        # Client-side pre-validation. Not strictly required (the server would
        # reject the same shape) but catches typos before the network round-trip
        # and produces a Pythonic error path (ValueError) instead of a 400.
        # _validate_scheme returns the normalized scheme; store it so
        # to_wire() emits the canonical lowercase form.
        self.scheme = _validate_scheme(self.scheme, "Match.scheme")
        if self.port is not None:
            if not isinstance(self.port, int) or isinstance(self.port, bool):
                raise ValueError(f"Match.port must be an int, got {type(self.port).__name__}")
            if self.port < 1 or self.port > 65535:
                raise ValueError(f"Match.port must be in [1, 65535], got {self.port}")
            if self.scheme is None:
                raise ValueError("Match.port requires Match.scheme to be set")
        _validate_match_targets(self.scheme, self.port, self.host, self.sni, "Match")

    def to_wire(self) -> Dict[str, Any]:
        out: Dict[str, Any] = {}
        if self.sni is not None:
            out["sni"] = self.sni
        if self.host is not None:
            out["host"] = self.host
        if self.method is not None:
            out["method"] = list(self.method)
        if self.path is not None:
            out["path"] = self.path
        if self.scheme is not None:
            out["scheme"] = self.scheme
        if self.port is not None:
            out["port"] = self.port
        # Match is mutable; validate the current values before sending them.
        return _normalize_match_dict(out)


@dataclass
class Inject:
    """
    Inject headers only on allowed requests. HTTP sends injected credentials
    in cleartext. HTTPS injection requires TLS interception (MITM) and a Host
    matching the SNI. TLS passthrough never injects headers.
    """
    header: str
    secret: str
    format: Optional[str] = None

    def __post_init__(self) -> None:
        _validate_inject_secret(self.secret, "Inject.secret")

    def render(self) -> str:
        """Render the final injected header value (preview helper)."""
        fmt = self.format or "${SECRET}"
        return fmt.replace("${SECRET}", self.secret)

    def to_wire(self) -> Dict[str, Any]:
        out: Dict[str, Any] = {"header": self.header, "secret": self.secret}
        if self.format is not None:
            out["format"] = self.format
        return out


@dataclass
class Action:
    """
    Rule action.

    - ``allow=True``: allow the request; optional credential injection.
    - ``allow=False``: reject (HTTP 403); ``inject`` is ignored if set.
    - ``audit`` defaults to ``"metadata"`` server-side when omitted.
    """
    allow: bool
    inject: Optional[List[Inject]] = None
    audit: Optional[AuditLevel] = None

    def to_wire(self) -> Dict[str, Any]:
        out: Dict[str, Any] = {"allow": self.allow}
        if self.audit is not None:
            out["audit"] = self.audit
        if self.inject is not None:
            out["inject"] = [i.to_wire() for i in self.inject]
        return out


@dataclass
class Rule:
    """
    Egress rule. ``name`` is a human-readable label used for audit logging.
    """
    name: str
    match: Match
    action: Action

    def to_wire(self) -> Dict[str, Any]:
        return {
            "name": self.name,
            "match": self.match.to_wire(),
            "action": self.action.to_wire(),
        }


# ── dict → wire normalization (lets callers pass plain dicts) ────────────────

# All match keys today are wire-identical (no camelCase rename needed
# after dropping sni_suffix/path_prefix). Kept as a no-op pass-through
# so callers passing a plain dict don't accidentally have their input
# mutated.


def _normalize_match_dict(m: Dict[str, Any]) -> Dict[str, Any]:
    out = dict(m)
    # Best-effort client-side validation for the port + scheme pair. Mirrors
    # Match.__post_init__ so dict-shaped and dataclass-shaped rules get the
    # same behavior. Errors here would otherwise surface as a 400 from the
    # server; catching them locally gives users a Pythonic ValueError with a
    # stack trace pointing at the offending call site.
    port = out.get("port")
    scheme = _validate_scheme(out.get("scheme"), "match.scheme")
    if scheme is not None:
        # Propagate the normalized (stripped, lowercased) scheme so the wire
        # form is canonical regardless of caller casing/whitespace.
        out["scheme"] = scheme
    if port is not None:
        if not isinstance(port, int) or isinstance(port, bool):
            raise ValueError(
                f"match.port must be an int, got {type(port).__name__}"
            )
        if port < 1 or port > 65535:
            raise ValueError(f"match.port must be in [1, 65535], got {port}")
        if scheme is None:
            raise ValueError("match.port requires match.scheme to be set")
    _validate_match_targets(scheme, port, out.get("host"), out.get("sni"), "match")
    return out


def _normalize_inject_dict(i: Dict[str, Any]) -> Dict[str, Any]:
    # No snake_case keys to translate today; pass through verbatim.
    out = dict(i)
    _validate_inject_secret(out.get("secret"), "inject.secret")
    return out


def _normalize_action_dict(a: Dict[str, Any]) -> Dict[str, Any]:
    out: Dict[str, Any] = {}
    for k, v in a.items():
        if k == "inject" and v is not None:
            out["inject"] = [_normalize_inject_dict(x) for x in v]
        else:
            out[k] = v
    return out


def _serialize_rule(rule: Any) -> Dict[str, Any]:
    """Serialize a Rule dataclass or a dict-shaped rule to the wire JSON.

    Accepts:
    - ``Rule`` instances → delegates to ``Rule.to_wire()``.
    - ``dict`` with the same wire keys (sni / host / method / path /
      scheme).
    """
    if isinstance(rule, Rule):
        return rule.to_wire()
    if not isinstance(rule, dict):
        raise TypeError(f"rule must be Rule or dict, got {type(rule).__name__}")

    out: Dict[str, Any] = {}
    if "name" in rule:
        out["name"] = rule["name"]
    if "match" in rule and rule["match"] is not None:
        out["match"] = _normalize_match_dict(rule["match"])
    if "action" in rule and rule["action"] is not None:
        out["action"] = _normalize_action_dict(rule["action"])
    return out


# ── E2B per-host request transforms compatibility ───────────────────────────
#
# E2B's ``network.rules`` accepts a host-keyed mapping of transforms:
#
#     network = {
#         "rules": {
#             "api.example.com": [
#                 {"transform": {"headers": {"X-Header": "Content"}}}
#             ]
#         }
#     }
#
# CubeEgress expresses the same intent as a list of L7 rules with credential
# ``inject`` entries:
#
#     Rule(
#         name="e2b-transform-api.example.com-0",
#         match=Match(host="api.example.com"),
#         action=Action(
#             allow=True,
#             inject=[Inject(header="X-Header", secret="Content")],
#         ),
#     )
#
# ``_convert_e2b_per_host_rules`` is the bridge: given an E2B-shaped dict, it
# returns a list of dicts that ``_serialize_rule`` can consume directly.
# A bare list (already CubeEgress-shaped) is passed through untouched so
# existing callers keep working.


def _is_e2b_per_host_rules(rules: Any) -> bool:
    """Return True iff *rules* looks like E2B's per-host transform mapping.

    The current CubeSandbox ``rules`` field is a list; E2B's is a dict keyed
    by host. The two shapes are unambiguous, so we use the type alone as the
    discriminator.
    """
    return isinstance(rules, dict)


def _convert_e2b_transform_to_inject(transform: Dict[str, Any]) -> List[Inject]:
    """Convert one E2B ``transform`` block to a list of :class:`Inject`.

    Today only ``transform.headers`` is documented; additional transform
    kinds are reported as ``ValueError`` so that silent drops never produce
    a sandbox that's missing credential injection the caller asked for.
    """
    if not isinstance(transform, dict):
        raise ValueError(
            f"network.rules transform must be a dict, got {type(transform).__name__}"
        )
    headers = transform.get("headers")
    if headers is None:
        raise ValueError("network.rules transform requires a 'headers' field")
    if not isinstance(headers, dict):
        raise ValueError(
            f"network.rules transform.headers must be a dict, got {type(headers).__name__}"
        )
    unknown = set(transform.keys()) - {"headers"}
    if unknown:
        raise ValueError(
            f"network.rules transform has unsupported keys: {sorted(unknown)!r}; "
            "only 'headers' is supported by the CubeEgress compatibility layer"
        )
    injects: List[Inject] = []
    for name, value in headers.items():
        if not isinstance(name, str) or not name:
            raise ValueError("network.rules transform.headers keys must be non-empty strings")
        if not isinstance(value, str):
            raise ValueError(
                f"network.rules transform.headers[{name!r}] must be a string, "
                f"got {type(value).__name__}"
            )
        injects.append(Inject(header=name, secret=value))
    return injects


def _convert_e2b_per_host_rules(rules: Dict[str, Any]) -> List[Dict[str, Any]]:
    """Convert E2B's per-host transform mapping to CubeEgress rule dicts.

    Each ``host -> [transform_entry, ...]`` pair fans out into one Rule per
    entry, preserving the original list order so audit logs and rule
    evaluation remain stable. The generated rule names use the
    ``e2b-transform-<host>[-<index>]`` convention to make compat-layer
    output identifiable in audit logs.

    The result is a list of plain dicts (not :class:`Rule` instances) so it
    flows through ``_serialize_rule`` unchanged and matches the shape that
    callers can already pass via ``network={"rules": [...]}``.
    """
    converted: List[Dict[str, Any]] = []
    for host, entries in rules.items():
        if not isinstance(host, str) or not host:
            raise ValueError(
                "network.rules host keys must be non-empty strings"
            )
        if not isinstance(entries, list):
            raise ValueError(
                f"network.rules[{host!r}] must be a list of transform entries, "
                f"got {type(entries).__name__}"
            )
        if not entries:
            # An empty list would fan out to zero rules and silently drop the
            # host the caller keyed in — the exact "silent drop" this
            # compatibility layer exists to prevent.
            raise ValueError(
                f"network.rules[{host!r}] is an empty list; every host must "
                "declare at least one transform entry"
            )
        for index, entry in enumerate(entries):
            if not isinstance(entry, dict):
                raise ValueError(
                    f"network.rules[{host!r}][{index}] must be a dict, "
                    f"got {type(entry).__name__}"
                )
            transform = entry.get("transform")
            if transform is None:
                raise ValueError(
                    f"network.rules[{host!r}][{index}] is missing the 'transform' field"
                )
            unknown = set(entry.keys()) - {"transform"}
            if unknown:
                raise ValueError(
                    f"network.rules[{host!r}][{index}] has unsupported keys: "
                    f"{sorted(unknown)!r}; only 'transform' is supported"
                )
            injects = _convert_e2b_transform_to_inject(transform)
            suffix = "" if len(entries) == 1 else f"-{index}"
            converted.append({
                "name": f"e2b-transform-{host}{suffix}",
                "match": {"host": host},
                "action": {
                    "allow": True,
                    "inject": [i.to_wire() for i in injects],
                },
            })
    return converted


def _normalize_rules_arg(rules: Any) -> List[Any]:
    """Return a list of rule items suitable for :func:`_serialize_rule`.

    Accepts:
    - ``None`` / empty → ``[]``.
    - ``dict`` → treated as E2B per-host transforms, expanded via
      :func:`_convert_e2b_per_host_rules`.
    - ``list`` / other iterable of ``Rule`` or rule-shaped dicts → returned
      as a list, untouched.
    """
    if not rules:
        return []
    if _is_e2b_per_host_rules(rules):
        return _convert_e2b_per_host_rules(rules)
    if isinstance(rules, list):
        return rules
    # Tolerate any other iterable so SDK callers can pass tuples/generators.
    try:
        return list(rules)
    except TypeError as exc:
        raise TypeError(
            f"network.rules must be a list or dict, got {type(rules).__name__}"
        ) from exc


DENY_ALL_IPV4_CIDR = "0.0.0.0/0"
ALLOW_OUT_DOMAIN_REQUIRES_DENY_ALL = (
    "When specifying allowed domains in allow_out, you must disable public "
    "outbound traffic or include '0.0.0.0/0' in deny_out to block all other traffic."
)


def _validate_allow_out_domains_require_deny_all(
    allow_out: list[str] | None,
    deny_out: list[str] | None,
    *,
    default_deny_all: bool = False,
) -> None:
    """Validate allow_out/deny_out targets client-side.

    Scoped allow_out entries (TCP/UDP/ICMP for IPs, HTTP/HTTPS for domains)
    must be well formed, deny_out takes none, and allow_out
    domains (port-scoped ones included) require all other egress to be denied.
    """
    from ._exceptions import ApiError

    for target in allow_out or []:
        if _target_host(target) == "0.0.0.0":
            raise ApiError(f"invalid allow_out target '{target}': cannot target 0.0.0.0", 400)
        if isinstance(target, str) and _is_port_scoped_target(target.strip()):
            _parse_port_scoped_target(target.strip())
    for target in deny_out or []:
        if isinstance(target, str) and _is_port_scoped_target(target.strip()):
            raise ApiError(
                f"invalid deny_out target '{target.strip()}': "
                "deny_out does not support port-scoped targets",
                400,
            )
    if not any(_is_domain_allow_out_target(target) for target in allow_out or []):
        return
    if default_deny_all or any(str(target).strip() == DENY_ALL_IPV4_CIDR for target in deny_out or []):
        return
    raise ApiError(ALLOW_OUT_DOMAIN_REQUIRES_DENY_ALL, 400)


def _build_network_update_body(network: Dict[str, Any]) -> Dict[str, Any]:
    """Translate ``Sandbox.update_network``'s single argument into the API body.

    The update endpoint takes the policy at the top level and carries
    ``allow_internet_access`` alongside it, so this flattens what
    :func:`_build_network_payload` nests. Only keys the caller actually supplied
    are emitted: the flag is presence-based, matching E2B, so omitting it is
    distinct from sending ``true``.
    """
    unknown = set(network) - _NETWORK_UPDATE_KEYS
    if unknown:
        raise ValueError(
            f"network has unsupported keys: {sorted(unknown)!r}; "
            f"supported keys are {sorted(_NETWORK_UPDATE_KEYS)!r}"
        )
    allow_internet_access = network.get("allow_internet_access", True)
    if not isinstance(allow_internet_access, bool):
        raise ValueError(
            "network.allow_internet_access must be a bool, got "
            f"{type(allow_internet_access).__name__}"
        )
    body = _build_network_payload(network, allow_internet_access=allow_internet_access)
    if "allow_internet_access" in network:
        body["allowInternetAccess"] = allow_internet_access
    return body


_NETWORK_UPDATE_KEYS = frozenset(
    {
        "allow_out",
        "deny_out",
        "rules",
        "allow_internet_access",
        "allow_public_traffic",
        "mask_request_host",
    }
)


def _build_network_payload(
    network: Dict[str, Any],
    *,
    allow_internet_access: bool = True,
) -> Dict[str, Any]:
    """Translate the SDK's snake_case ``network`` argument into the API body.

    Shared by sandbox creation and :meth:`Sandbox.update_network` so both accept
    exactly the same argument shape and run the same client-side validation.
    """
    _validate_allow_out_domains_require_deny_all(
        network.get("allow_out"),
        network.get("deny_out"),
        default_deny_all=not allow_internet_access,
    )
    net: Dict[str, Any] = {}
    if "allow_out" in network:
        net["allowOut"] = network["allow_out"]
    if "deny_out" in network:
        net["denyOut"] = network["deny_out"]
    if "allow_public_traffic" in network:
        net["allowPublicTraffic"] = network["allow_public_traffic"]
    if "mask_request_host" in network:
        net["maskRequestHost"] = network["mask_request_host"]
    if network.get("rules"):
        # ``rules`` accepts either CubeEgress's list-of-Rule shape or E2B's
        # per-host transform mapping (``{host: [{transform: {...}}]}``).
        # ``_normalize_rules_arg`` collapses both into a list of rule dicts
        # that ``_serialize_rule`` understands.
        normalized_rules = _normalize_rules_arg(network["rules"])
        if normalized_rules:
            net["rules"] = [_serialize_rule(r) for r in normalized_rules]
    return net


def _is_port_scoped_target(target: str) -> bool:
    """Whether an allow_out entry uses the port-scoped syntax.

    IPv6 literals and CIDRs also contain ':' but are not port-scoped.
    """
    import ipaddress

    if ":" not in target:
        return False
    try:
        ipaddress.IPv6Address(target.split("/", 1)[0])
        return False
    except ValueError:
        return True


def _parse_port_scoped_target(target: str) -> str:
    """Parse ``"<ip>:<port>:tcp|udp"``, ``"<ip>:icmp"``, or ``"<domain>:<port>:http|https"``.

    Returns the normalized host string (IPv4 or domain). Raises
    :class:`ApiError` (400) on invalid syntax or disallowed protocol for the
    host kind.
    """
    import ipaddress

    from ._exceptions import ApiError

    def bad(reason: str) -> ApiError:
        return ApiError(f"invalid allow_out target '{target}': {reason}", 400)

    parts = target.split(":")
    if len(parts) not in (2, 3):
        raise bad("want <ip>:<port>:tcp|udp, <ip>:icmp, or <domain>:<port>:http|https")

    host = parts[0]
    if "/" in host:
        # "<ip>/32" names the same single address; anything wider cannot carry a port.
        addr, prefix = host.split("/", 1)
        try:
            single_ipv4 = prefix == "32" and ipaddress.ip_address(addr).version == 4
        except ValueError:
            single_ipv4 = False
        if not single_ipv4:
            raise bad(
                "a port-scoped target must be a single IPv4 address (optionally /32) "
                "or a domain, not a CIDR"
            )
        host = addr
    if not host:
        raise bad("empty host")

    is_ip = False
    try:
        if ipaddress.ip_address(host).version == 4:
            is_ip = True
        else:
            raise ApiError(f"unsupported allow_out IP target: {target}", 400)
    except ValueError:
        if _is_dotted_decimal_like_target(host):
            raise ApiError(f"unsupported allow_out IP target: {target}", 400)
        if not _is_domain_allow_out_target(host):
            raise ApiError(f"invalid allow_out domain target: {target}", 400)

    if is_ip:
        if len(parts) == 2:
            if parts[1].lower() != "icmp":
                raise bad("want <ip>:<port>:tcp, <ip>:<port>:udp or <ip>:icmp")
            return host
        port, proto = parts[1], parts[2].lower()
        if proto == "icmp":
            raise bad("icmp takes no port, use <ip>:icmp")
        if proto not in ("tcp", "udp"):
            raise bad("IP port-scoped protocol must be tcp or udp")
        canonical = port.isascii() and port.isdigit() and not port.startswith("0")
        if not (canonical and len(port) <= 5 and int(port) <= 65535):
            raise bad("port must be a decimal number in 1-65535")
        return host

    # Domain target: must be <domain>:<port>:http|https.
    if len(parts) != 3:
        raise bad("domain port-scoped targets must be <domain>:<port>:http|https")
    port, proto = parts[1], parts[2].lower()
    if proto not in ("http", "https"):
        raise bad("domain port-scoped protocol must be http or https")
    canonical = port.isascii() and port.isdigit() and not port.startswith("0")
    if not (canonical and len(port) <= 5 and int(port) <= 65535):
        raise bad("port must be a decimal number in 1-65535")
    return host


def _is_domain_allow_out_target(target: object) -> bool:
    import ipaddress

    if not isinstance(target, str):
        return False
    target = target.strip()
    if _is_port_scoped_target(target):
        from ._exceptions import ApiError

        try:
            host = _parse_port_scoped_target(target)
        except ApiError:
            return False
        try:
            ipaddress.ip_address(host)
            return False
        except ValueError:
            return True
    if not target or "/" in target:
        return False
    try:
        ipaddress.ip_address(target)
        return False
    except ValueError:
        pass
    if _is_dotted_decimal_like_target(target):
        return False

    domain = target.rstrip(".").lower()
    if domain.startswith("*."):
        domain = domain[2:]
    elif "*" in domain:
        return False
    return _is_valid_dns_domain_name(domain)


def _is_dotted_decimal_like_target(target: str) -> bool:
    parts = target.rstrip(".").split(".")
    return len(parts) == 4 and all(part and part.isdigit() for part in parts)


def _is_valid_dns_domain_name(domain: str) -> bool:
    labels = domain.split(".")
    return bool(domain) and len(domain) < 255 and all(
        label
        and len(label) <= 63
        and not label.startswith("-")
        and not label.endswith("-")
        and all(ch.isalnum() or ch == "-" for ch in label)
        for label in labels
    )
