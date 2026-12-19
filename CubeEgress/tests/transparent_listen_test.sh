#!/usr/bin/env bash
# Run with make test-transparent-listen, without NET_ADMIN or NET_RAW.
set -euo pipefail

conf=$(mktemp)
trap 'rm -f "$conf"' EXIT
for module in http stream; do
    printf 'events {}\n%s { server { listen 127.0.0.1:28443 transparent; return 204; } }\n' "$module" > "$conf"
    if output=$(openresty -t -c "$conf" 2>&1); then
        echo "$module: transparent listener accepted without privileges" >&2
        exit 1
    fi
    if [[ $output != *"setsockopt(IP_TRANSPARENT)"* ]]; then
        echo "$module: unexpected configuration error: $output" >&2
        exit 1
    fi
    echo "$module: unavailable transparent listener rejected"
done
