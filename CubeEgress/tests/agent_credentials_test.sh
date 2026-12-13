#!/usr/bin/env bash
set -euo pipefail
src=$(cd "$(dirname "$0")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -f "$fixture/cert" "$fixture/key"; rmdir "$fixture"' EXIT
openssl req -newkey rsa:2048 -nodes -x509 -days 1 -subj /CN=api.test \
  -addext 'subjectAltName=DNS:api.test,DNS:public.test,DNS:blocked.test,DNS:sub.api.test,DNS:notapi.test' \
  -keyout "$fixture/key" -out "$fixture/cert" 2>/dev/null
docker run --rm -i --network none -v "$src:/src:ro" -v "$fixture:/fixture:ro" \
  --entrypoint sh openresty/openresty:alpine-fat <<'SCRIPT'
set -eu
mkdir -p /tmp/ngx/logs
openresty -p /tmp/ngx -c /src/tests/agent_credentials.conf
trap 'openresty -p /tmp/ngx -c /src/tests/agent_credentials.conf -s stop' EXIT
admin=http://127.0.0.1:9091/admin/v1/policies/127.0.0.1
a=cube_ph_$(printf '%064d' 1)
b=cube_ph_$(printf '%064d' 2)
rule='{"id":"allow","match":{"host":"*"},"action":{"allow":true}}'
deny='{"id":"deny","match":{"host":"blocked.test"},"action":{"allow":false}}'
first='{"placeholder":"'"$a"'","allowed_hosts":["api.test"],"header":true,"secret":"first"}'
second='{"placeholder":"'"$b"'","allowed_hosts":["api.test"],"body":true,"header":true,"secret":"a&b"}'
put() {
    curl -fsS -X PUT "$admin" -d '{"policy_id":"vm","rules":['"$deny,$rule"'],"credentials":['"$1"']}' >/dev/null
}
request() {
    host=$1
    shift
    curl -sS --cacert /fixture/cert --resolve "$host:443:127.0.0.1" "$@" "https://$host/${endpoint:-}"
}
expect() { if [ "$1" != "$2" ]; then echo "expected '$1', got '$2'" >&2; exit 1; fi; }
put "$first,$second"
if curl -fsS "$admin" | grep -Eq 'first|cube_ph_|a&b'; then exit 1; fi
expect '||' "$(request api.test)"
expect 'Bearer first|a&b:first|' "$(request api.test -H "Authorization: Bearer $a" -H "X-Key: $b:$a")"
expect "Bearer $a||" "$(request public.test -H "Authorization: Bearer $a")"
expect '403' "$(request blocked.test -w '%{http_code}' -o /dev/null -H "X-Key: $a")"
expect 'Basic dTpmaXJzdA==||' "$(request api.test -u "u:$a")"
expect "||{\"x\":\"$a:a&b\"}" "$(request api.test -H 'Content-Type: application/json' -d "{\"x\":\"$a:$b\"}")"
expect '||token=a%26b' "$(request api.test -H 'Transfer-Encoding: chunked' -d "token=$b")"
pad=$(printf '%016370d' 0)
expect "||token=${pad}a%26b" "$(request api.test -d "token=${pad}${b}")"
# The rewrite cap is not a host-wide upload cap. Compare the actual
# upstream body in memory and on disk, including an unbound key.
head -c 9437184 /dev/zero | tr '\000' x >/tmp/pad
{ printf '{"data":"'; cat /tmp/pad; printf '"}'; } >/tmp/plain
{ printf 'data='; cat /tmp/pad; printf '%s' "$a"; } >/tmp/unbound
{ printf 'data='; cat /tmp/pad; printf '%s' "$b"; } >/tmp/oversize
# A short input can still exceed the limit after substitution.
put "$(echo "$second" | sed "s/a&b/$(printf '%04096d' 0)/")"
awk -v ph="$b" 'BEGIN {printf "data="; for(i=0;i<2049;i++) printf "%s",ph}' >/tmp/expand
for endpoint in digest memory; do
    for transfer in 'Transfer-Encoding:' 'Transfer-Encoding: chunked'; do
        expect "$(md5sum /tmp/plain | cut -d' ' -f1)" "$(request api.test -H "$transfer" -H 'Content-Type: application/json' --data-binary @/tmp/plain)"
        expect "$(md5sum /tmp/unbound | cut -d' ' -f1)" "$(request api.test -H "$transfer" --data-binary @/tmp/unbound)"
        for input in /tmp/oversize /tmp/expand; do
            expect 413 "$(request api.test -H "$transfer" --data-binary @"$input" -o /dev/null -w '%{http_code}')"
        done
    done
done
endpoint=
put "$(echo "$first" | sed 's/"api.test"/"*.api.test"/')"
expect '|first|' "$(request sub.api.test -H "X-Key: $a")"
expect "|$a|" "$(request api.test -H "X-Key: $a")"
expect "|$a|" "$(request notapi.test -H "X-Key: $a")"
put "$second"
expect "|$a:a&b|" "$(request api.test -H "X-Key: $a:$b")"
expect '||' "$(request api.test)"
echo 'agent credentials: PASS'
SCRIPT
