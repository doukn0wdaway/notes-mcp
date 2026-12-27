#!/usr/bin/env bash
# smoke.sh — check a live notesd over MCP without access to its database.
#
#   NOTES_URL=https://notes.example.com NOTES_TOKEN=nk_... ./scripts/smoke.sh
#
# Writes to project smoke-<timestamp> and marks everything written as dead at the end.
# It deletes nothing physically and does not touch foreign records.
set -euo pipefail

URL="${NOTES_URL:-http://127.0.0.1:8080}"
TOKEN="${NOTES_TOKEN:?NOTES_TOKEN is required}"
PROJECT="smoke-$(date +%s)"
CLEANUP=()

pass() { printf '  ok   %s\n' "$1"; }
fail() { printf '  FAIL %s\n' "$1" >&2; exit 1; }

rpc() {
  curl -fsS -X POST "$URL/mcp" \
    -H "Authorization: Bearer $TOKEN" \
    -H 'Content-Type: application/json' \
    -d "$1"
}

call() {
  local name="$1" args="$2"
  rpc "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"$name\",\"arguments\":$args}}"
}

text() { jq -r '.result.content[0].text // empty'; }
is_error() { jq -e '.result.isError == true' >/dev/null; }

echo "notes smoke · $URL · project $PROJECT"

echo "transport"
code=$(curl -s -o /dev/null -w '%{http_code}' "$URL/healthz")
[ "$code" = 200 ] && pass "healthz 200" || fail "healthz $code"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$URL/mcp" -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"ping"}')
[ "$code" = 401 ] && pass "no token → 401" || fail "no token → $code"
init=$(rpc '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"smoke","version":"1"}}}')
echo "$init" | jq -e '.result.instructions | length > 100' >/dev/null && pass "initialize carries instructions" || fail "initialize: $init"
tools=$(rpc '{"jsonrpc":"2.0","id":2,"method":"tools/list"}' | jq -r '.result.tools[].name' | sort | tr '\n' ' ')
for want in dump forget get project_set recall remember_fact revise; do
  case " $tools " in *" $want "*) ;; *) fail "tool $want missing ($tools)";; esac
done
pass "tools: $tools"

echo "write"
out=$(call remember_fact "{\"subject\":\"zellij\",\"text\":\"terminal multiplexer, layouts in ~/.config/zellij\",\"project\":\"$PROJECT\"}")
is_error <<<"$out" && fail "remember_fact: $out"
ZELLIJ=$(jq -r '.result.content[0].text' <<<"$out" | awk '{print $1}')
CLEANUP+=("$ZELLIJ")
pass "remember_fact $ZELLIJ"

out=$(call project_set "{\"project\":\"$PROJECT\",\"key\":\"secrets\",\"value\":\"sops ops/secrets.enc.yaml\"}")
is_error <<<"$out" && fail "project_set: $out"
pass "project_set secrets"

out=$(call dump "{\"text\":\"raw thought about $PROJECT\",\"project\":\"$PROJECT\"}")
is_error <<<"$out" && fail "dump: $out"
pass "dump $(text <<<"$out")"

out=$(call remember_fact "{\"subject\":\"sops\",\"text\":\"secrets are encrypted with sops, key in ops/secrets.enc.yaml\",\"project\":\"$PROJECT\"}")
SOPS=$(text <<<"$out" | awk '{print $1}')
CLEANUP+=("$SOPS")
out=$(call remember_fact '{"subject":"archivo-black","text":"Archivo Black has no Cyrillic","project":"other-project"}')
OTHER=$(text <<<"$out" | awk '{print $1}')
CLEANUP+=("$OTHER")
pass "facts for filter check"

echo "read"
out=$(call recall "{\"query\":\"zellij\",\"project\":\"$PROJECT\"}")
grep -q "$ZELLIJ" <<<"$(text <<<"$out")" && pass "recall exact subject" || fail "recall zellij: $out"

out=$(call recall "{\"query\":\"multiplexers\"}")
grep -q "$ZELLIJ" <<<"$(text <<<"$out")" && pass "recall stemmed" || fail "recall multiplexers: $out"

out=$(call recall "{\"query\":\"where is the sops key\"}")
grep -q "secrets: sops" <<<"$(text <<<"$out")" && pass "recall kv" || fail "recall sops: $out"

out=$(call recall "{\"query\":\"archivo\",\"project\":\"$PROJECT\"}")
grep -q "more:" <<<"$(text <<<"$out")" && pass "project filter reports what it cut" || fail "outside line: $out"

out=$(call get "{\"id\":\"$ZELLIJ\"}")
grep -q "zellij" <<<"$(text <<<"$out")" && pass "get by id" || fail "get: $out"

out=$(call recall '{"query":"something completely absent from memory"}')
grep -q "0 matches" <<<"$(text <<<"$out")" && pass "honest zero result" || fail "zero: $out"

echo "revisions"
out=$(call revise "{\"id\":\"$ZELLIJ\",\"rev\":999,\"patch\":{\"text\":\"x\"},\"reason\":\"smoke\"}")
is_error <<<"$out" && grep -q "409" <<<"$(text <<<"$out")" && pass "stale rev → 409" || fail "stale rev: $out"

out=$(call revise "{\"id\":\"$ZELLIJ\",\"rev\":1,\"patch\":{\"text\":\"terminal multiplexer and tabs\"},\"reason\":\"smoke\"}")
is_error <<<"$out" && fail "revise: $out"
pass "revise rev 1 → $(text <<<"$out")"

out=$(call forget "{\"id\":\"$ZELLIJ\",\"reason\":\"smoke cleanup\"}")
is_error <<<"$out" && fail "forget: $out"
out=$(call recall "{\"query\":\"zellij\"}")
grep -q "$ZELLIJ" <<<"$(text <<<"$out")" && fail "dead record still recalled" || pass "forgotten record is not recalled"

echo "cleanup"
for id in "${CLEANUP[@]}"; do
  call forget "{\"id\":\"$id\",\"reason\":\"smoke cleanup\"}" >/dev/null || true
done
echo "PASS"
