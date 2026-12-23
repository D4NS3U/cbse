# Copyright 2025-2026 Daniel Seufferth
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Common database endpoint contract module for the runner.

Classifies a database host as a DNS name or an IPv4/IPv6 literal, resolves DNS
hosts to an ordered, de-duplicated address list, and dials candidate
addresses in resolver order under a shared 10-second deadline; the first
successful connection owns the dial and remaining addresses are not
contacted. The connection is NOT closed by dial: the caller owns the
connection's lifecycle.

This module is transport-agnostic: the caller supplies a connector callable
``connect(host, port, user, password, dbname, timeout_seconds) -> conn`` so
the dispatcher is independently testable without a real PostgreSQL driver.
The runner wires a psycopg-based connector for its Result DB client.

The module ships as a single flat file so it can be carried both baked in
the generated runner image and as a flat ConfigMap data entry mounted at
/opt/cbse/config (the accepted file data is a flat map of UTF-8 filename to
text and cannot express subdirectory package layout). It mirrors the Go
contracts shipped by the Experiment Operator probe and the Translator
template's internal/databaseendpoint dispatcher so all three clients
classify, order, de-duplicate, time-bound, and fall back identically.
"""

import ipaddress
import re
import socket
import time

HOST_DNS = "dns"
HOST_IPV4 = "ipv4"
HOST_IPV6 = "ipv6"

RESOLUTION_DEADLINE_SECONDS = 10.0

_DNS_LABEL = r"[a-z0-9]([-a-z0-9]*[a-z0-9])?"
_DNS_SUBDOMAIN_RE = re.compile(r"^{}(\.{})*$".format(_DNS_LABEL, _DNS_LABEL))


def _is_dns_subdomain(s):
    if not s or len(s) > 253:
        return False
    return _DNS_SUBDOMAIN_RE.match(s) is not None


def classify_host(host):
    """Trim and classify a database host per the alpha4 common endpoint contract.

    Returns a (kind, normalized) tuple where kind is one of HOST_DNS, HOST_IPV4,
    HOST_IPV6 and normalized is the canonical host string. Empty, bracketed,
    zone-scoped, URL-scheme, path, query, fragment, embedded-port, and
    Unix-socket hosts raise ValueError.
    """
    if host is None:
        raise ValueError("database host is required")
    trimmed = host.strip()
    if trimmed == "":
        raise ValueError("database host is required")
    if trimmed.startswith("[") or trimmed.endswith("]"):
        raise ValueError("database host {!r} must be an unbracketed address".format(trimmed))
    if any(c in trimmed for c in "/?#"):
        raise ValueError("database host {!r} must not contain a scheme, path, query, or fragment".format(trimmed))
    if "%" in trimmed:
        raise ValueError("database host {!r} must not contain an IPv6 zone identifier".format(trimmed))
    try:
        addr = ipaddress.ip_address(trimmed)
    except ValueError:
        addr = None
    if addr is not None:
        if isinstance(addr, ipaddress.IPv4Address):
            return (HOST_IPV4, str(addr))
        if isinstance(addr, ipaddress.IPv6Address):
            if addr.ipv4_mapped is not None:
                raise ValueError("database host {!r} is an IPv4-mapped address".format(trimmed))
            return (HOST_IPV6, str(addr))
    # Not a literal address. A DNS subdomain has no colon.
    if ":" in trimmed:
        raise ValueError("database host {!r} must not contain an embedded port".format(trimmed))
    if not _is_dns_subdomain(trimmed):
        raise ValueError("database host {!r} is not a valid lowercase DNS subdomain".format(trimmed))
    return (HOST_DNS, trimmed)


def _validate_dns_host(host):
    """Reject obviously non-DNS hosts: empty, bracketed, zone-scoped, whitespace,
    or containing a colon (a DNS subdomain has no colon).
    """
    if host is None:
        raise ValueError("dns host is required")
    if host == "":
        raise ValueError("dns host is required")
    if host != host.strip():
        raise ValueError("dns host {!r} must not contain surrounding whitespace".format(host))
    if any(c in host for c in "[] \t"):
        raise ValueError("dns host {!r} must be a bare hostname".format(host))
    if "%" in host:
        raise ValueError("dns host {!r} must not contain a zone identifier".format(host))
    if ":" in host:
        raise ValueError("dns host {!r} must not contain an embedded port".format(host))


def _default_resolver(host):
    """Resolve host through the process getaddrinfo for both A and AAAA records
    and return a list of canonical IP address strings in resolver order.
    """
    out = []
    try:
        infos = socket.getaddrinfo(host, None, type=socket.SOCK_STREAM)
    except socket.gaierror as exc:
        raise ValueError("resolve database host {!r}: {}".format(host, exc))
    for family, _stype, _proto, _canon, sockaddr in infos:
        ip = sockaddr[0]
        try:
            normalized = str(ipaddress.ip_address(ip))
        except ValueError:
            continue
        out.append(normalized)
    return out


def _resolve_dns(host, resolver=None):
    """Resolve host to an ordered, de-duplicated list of canonical IP address
    strings. A None resolver uses the process getaddrinfo. A custom resolver
    is a callable taking the host and returning a list of address strings. An
    empty result or a resolver error raises ValueError.
    """
    _validate_dns_host(host)
    if resolver is None:
        addrs = _default_resolver(host)
    else:
        addrs = resolver(host)
        if addrs is None:
            addrs = []
    seen = set()
    out = []
    for raw in addrs:
        if raw is None:
            continue
        try:
            normalized = str(ipaddress.ip_address(raw))
        except ValueError:
            continue
        if normalized in seen:
            continue
        seen.add(normalized)
        out.append(normalized)
    if not out:
        raise ValueError("database host {!r} resolved to no addresses".format(host))
    return out


def _ipv4_addresses(host):
    """Validate that host is a literal IPv4 address and return its single
    normalized candidate address. Bracketed, zone-scoped, or non-IPv4 values
    raise ValueError.
    """
    if host is None:
        raise ValueError("ipv4 host is required")
    trimmed = host.strip()
    if trimmed == "":
        raise ValueError("ipv4 host is required")
    if trimmed.startswith("[") or trimmed.endswith("]"):
        raise ValueError("ipv4 host {!r} must be an unbracketed address".format(trimmed))
    if "%" in trimmed:
        raise ValueError("ipv4 host {!r} must not contain a zone identifier".format(trimmed))
    try:
        addr = ipaddress.ip_address(trimmed)
    except ValueError as exc:
        raise ValueError("ipv4 host {!r} is not a literal IPv4 address: {}".format(trimmed, exc))
    if not isinstance(addr, ipaddress.IPv4Address):
        raise ValueError("ipv4 host {!r} is not an IPv4 address".format(trimmed))
    return [str(addr)]


def _ipv6_addresses(host):
    """Validate that host is a literal IPv6 address without brackets or a zone
    identifier and return its single normalized candidate address. Bracketed,
    zone-scoped, and IPv4-mapped forms are rejected so an established
    connection cannot be re-resolved to a different scope.
    """
    if host is None:
        raise ValueError("ipv6 host is required")
    trimmed = host.strip()
    if trimmed == "":
        raise ValueError("ipv6 host is required")
    if trimmed.startswith("[") or trimmed.endswith("]"):
        raise ValueError("ipv6 host {!r} must be an unbracketed address".format(trimmed))
    if "%" in trimmed:
        raise ValueError("ipv6 host {!r} must not contain a zone identifier".format(trimmed))
    try:
        addr = ipaddress.ip_address(trimmed)
    except ValueError as exc:
        raise ValueError("ipv6 host {!r} is not a literal IPv6 address: {}".format(trimmed, exc))
    if not isinstance(addr, ipaddress.IPv6Address):
        raise ValueError("ipv6 host {!r} is not an IPv6 address".format(trimmed))
    if addr.ipv4_mapped is not None:
        raise ValueError("ipv6 host {!r} is an IPv4-mapped address".format(trimmed))
    return [str(addr)]


def resolve_addresses(kind, host, resolver=None):
    """Resolve a classified database host to an ordered, de-duplicated list of
    canonical IP address strings. A literal IPv4 or IPv6 address yields a
    single normalized address without DNS. A DNS host is resolved anew through
    the resolver (None uses the process getaddrinfo).
    """
    if kind == HOST_IPV4:
        return _ipv4_addresses(host)
    if kind == HOST_IPV6:
        return _ipv6_addresses(host)
    return _resolve_dns(host, resolver)


def dial(ep, resolver=None, connector=None, deadline=None):
    """Classify the endpoint, resolve it, and dial candidate addresses in
    resolver order under a shared deadline. The first successful connection
    owns the dial; remaining addresses are not contacted.

    ``ep`` is a mapping with keys host, port, user, password, dbname.
    ``connector`` is a callable
    ``connect(host, port, user, password, dbname, timeout_seconds) -> conn``
    and is required. ``deadline`` is the shared deadline in seconds (defaults
    to RESOLUTION_DEADLINE_SECONDS). Returns a dict with conn, host, and kind.
    """
    if connector is None:
        raise ValueError("database dial requires a connector")
    if deadline is None:
        deadline = RESOLUTION_DEADLINE_SECONDS
    kind, normalized = classify_host(ep["host"])
    addresses = resolve_addresses(kind, normalized, resolver)
    deadline_ts = time.monotonic() + deadline
    last_err = None
    for host in addresses:
        remaining = deadline_ts - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("database dial exceeded the shared deadline")
        try:
            conn = connector(host, ep["port"], ep.get("user"), ep.get("password"), ep.get("dbname"), remaining)
        except Exception as exc:  # noqa: BLE001 - any connect failure tries the next address
            last_err = exc
            # If the failed attempt consumed the shared deadline, the dial is
            # timed out rather than merely exhausted of addresses.
            if time.monotonic() >= deadline_ts:
                raise TimeoutError("database dial exceeded the shared deadline") from exc
            continue
        return {"conn": conn, "host": host, "kind": kind}
    raise ValueError("connect database {}:{}: {}".format(normalized, ep["port"], last_err))
