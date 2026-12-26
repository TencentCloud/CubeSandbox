#!/usr/bin/env bash
set -euo pipefail
src=$(cd "$(dirname "$0")/.." && pwd)
fixture=$(mktemp -d)
trap 'rm -f "$fixture/cert" "$fixture/key"; rmdir "$fixture"' EXIT
openssl req -newkey rsa:2048 -nodes -x509 -days 1 -subj /CN=api.test \
  -addext 'subjectAltName=DNS:api.test,DNS:public.test,DNS:blocked.test,DNS:sub.api.test,DNS:notapi.test' \
  -keyout "$fixture/key" -out "$fixture/cert" 2>/dev/null
docker run --rm -i --network none -e CUBE_EGRESS_DEBUG_DUMP=1 -v "$src:/src:ro" -v "$fixture:/fixture:ro" \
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
# The same host serves public probes and CLI traffic. Only matched
# requests suppress debug dumps and the sensitive fields in audit.
decision() {
    request api.test -D - -o /dev/null "$@" | tr -d '\r' | awk 'tolower($1)=="x-lab-decision:" {print $2}'
}
expect ordinary "$(decision -A public-agent -H 'X-Trace: ordinary-probe')"
expect matched "$(decision -A private-agent -H "Authorization: Bearer $a" -H 'X-Trace: private-probe')"
grep -q 'ordinary-probe' /tmp/test-debug.log
grep -q 'ordinary-probe' /tmp/test-audit.jsonl
grep -q '"user_agent":"public-agent"' /tmp/test-audit.jsonl
grep -Fq '"user_agent":"[redacted]"' /tmp/test-audit.jsonl
if grep -Eq 'private-probe|private-agent|Bearer first' /tmp/test-debug.log /tmp/test-audit.jsonl; then exit 1; fi
expect ordinary "$(decision -H "X-Key: $a" -H 'Connection: X-Key')"
expect matched "$(decision -H "Authorization: Bearer $a")"
expect matched "$(decision -d "token=$b")"
expect ordinary "$(decision -d "token=$a")"
# A rewritten field has one 8192-byte budget, including Basic re-encoding.
large=$(printf '%04096d' 0)
put "$(echo "$first" | sed "s/first/$large/")"
status() { request api.test -o /dev/null -w '%{http_code}' "$@"; }
expect 431 "$(status -H "X-Key: x$a$a")"
expect 431 "$(status -H "X-Key: $a${a}x")"
expect 431 "$(status -u "u:$a$a")"
expect 431 "$(status -u "u:$a$(printf '%02200d' 0)")"
expect 200 "$(status -H "X-Key: $a$a")"
expect 200 "$(status -H "X-Key: x$large$large")"
put "$first,$second"
head -c 131072 /dev/zero | tr '\000' p >/tmp/no-token
expect ordinary "$(decision --data-binary @/tmp/no-token)"
expect "$(md5sum /tmp/no-token | cut -d' ' -f1)" "$(endpoint=digest request api.test --data-binary @/tmp/no-token)"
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
        # Oversized inputs are never searched, even when a token is at the end.
        expect "$(md5sum /tmp/oversize | cut -d' ' -f1)" "$(request api.test -H "$transfer" --data-binary @/tmp/oversize)"
        expect 413 "$(status -H "$transfer" --data-binary @/tmp/expand)"
    done
done
# Three 72-byte placeholders become 146 + 35 + 35 bytes after JSON
# escaping. Both orders must fit exactly, including at the end of a file.
limit=$((8 * 1024 * 1024))
{ printf '{"x":"'; head -c $((limit - 8 - 3 * 72)) /tmp/pad; } >/tmp/prefix
grow="$(printf '%0144d' 0)"'\"'
shrink=$(printf '%035d' 0)
{ cat /tmp/prefix; printf 'x%s%s%s"}' "$b" "$b" "$b"; } >/tmp/original-over
c=cube_ph_$(printf '%064d' 3)
body_binding() {
    printf '{"placeholder":"%s","allowed_hosts":["api.test"],"body":true,"secret":"%s"}' "$1" "$2"
}
put "$(body_binding "$a" "$grow"),$(body_binding "$b" "$shrink"),$(body_binding "$c" "${grow}x")"
check_boundary() {
    { cat /tmp/prefix; printf '%s"}' "$1"; } >/tmp/boundary
    { cat /tmp/prefix; printf '%s"}' "$2"; } >/tmp/expected
    { cat /tmp/prefix; printf '%s"}' "$3"; } >/tmp/expanded-over
    expect "$limit" "$(wc -c </tmp/boundary)"
    expect "$limit" "$(wc -c </tmp/expected)"
    digest=$(md5sum /tmp/expected | cut -d' ' -f1)
    for endpoint in digest memory; do
        for transfer in 'Transfer-Encoding:' 'Transfer-Encoding: chunked'; do
            expect "$digest" "$(request api.test -H "$transfer" -H 'Content-Type: application/json' --data-binary @/tmp/boundary)"
            expect "$(md5sum /tmp/original-over | cut -d' ' -f1)" "$(request api.test -H "$transfer" -H 'Content-Type: application/json' --data-binary @/tmp/original-over)"
            expect 413 "$(status -H "$transfer" -H 'Content-Type: application/json' --data-binary @/tmp/expanded-over)"
        done
    done
}
check_boundary "$a$b$b" "$grow$shrink$shrink" "$c$b$b"
check_boundary "$b$b$a" "$shrink$shrink$grow" "$b$b$c"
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
