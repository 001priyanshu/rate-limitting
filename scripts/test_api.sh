#!/usr/bin/env bash
# End-to-end tests for the rate-limit service.
# Assumes the server is reachable at $BASE_URL (default http://localhost:8080).
# Each test uses a unique user_id so previous runs can't taint Redis state.

set -uo pipefail

BASE_URL="${BASE_URL:-http://localhost:8080}"
RUN_ID="${RUN_ID:-$(date +%s)}"

PASS=0
FAIL=0

if [[ -t 1 ]]; then
  red=$'\033[0;31m'; green=$'\033[0;32m'; yellow=$'\033[0;33m'
  blue=$'\033[0;34m'; bold=$'\033[1m'; nc=$'\033[0m'
else
  red=""; green=""; yellow=""; blue=""; bold=""; nc=""
fi

section() { printf "\n%s▶ %s%s\n" "$bold$blue" "$1" "$nc"; }
pass()    { printf "  %s✓%s %s\n" "$green" "$nc" "$1"; PASS=$((PASS+1)); }
fail()    { printf "  %s✗%s %s\n" "$red" "$nc" "$1"; FAIL=$((FAIL+1)); }
info()    { printf "    %s%s%s\n" "$yellow" "$1" "$nc"; }

BODY_FILE="$(mktemp)"
HEADER_FILE="$(mktemp)"
trap 'rm -f "$BODY_FILE" "$HEADER_FILE"' EXIT

http_get()  { curl -s -o "$BODY_FILE" -D "$HEADER_FILE" -w "%{http_code}" "$BASE_URL$1"; }
http_post() {
  curl -s -o "$BODY_FILE" -D "$HEADER_FILE" -w "%{http_code}" \
    -X POST -H "Content-Type: application/json" -d "$2" "$BASE_URL$1"
}
hdr() { grep -i "^$1:" "$HEADER_FILE" | awk '{print $2}' | tr -d '\r'; }

echo "${bold}Running e2e tests against $BASE_URL (run id: $RUN_ID)${nc}"

# ---------- 1. health -------------------------------------------------------
section "health check"
code=$(http_get /healthz)
[[ "$code" == "200" ]] && pass "GET /healthz → 200" || fail "GET /healthz → $code"

# ---------- 2. POST /request happy path -------------------------------------
section "POST /request happy path"
u="happy-$RUN_ID"
code=$(http_post /request "{\"user_id\":\"$u\",\"payload\":{\"n\":1}}")
body=$(cat "$BODY_FILE")
limit=$(hdr X-RateLimit-Limit)
remaining=$(hdr X-RateLimit-Remaining)
if [[ "$code" == "202" ]] && echo "$body" | grep -q accepted; then
  pass "first request accepted (202)"
  info "X-RateLimit-Limit=$limit X-RateLimit-Remaining=$remaining"
else
  fail "code=$code body=$body"
fi

# ---------- 3. POST rate limit: 5 allowed, rest 429 -------------------------
section "POST /request rate limit (5 allowed → 429 thereafter)"
u="rl-$RUN_ID"
codes=()
for i in $(seq 1 7); do
  c=$(http_post /request "{\"user_id\":\"$u\",\"payload\":{\"i\":$i}}")
  codes+=("$c")
done
accepted=$(printf "%s\n" "${codes[@]}" | grep -c '^202$' || true)
rejected=$(printf "%s\n" "${codes[@]}" | grep -c '^429$' || true)
info "status codes in order: ${codes[*]}"
if [[ "$accepted" == "5" && "$rejected" == "2" ]]; then
  pass "exactly 5×202 + 2×429"
else
  fail "expected 5×202 + 2×429, got ${accepted}×202 + ${rejected}×429"
fi

# ---------- 4. 429 response shape -------------------------------------------
section "429 response includes Retry-After + error body"
code=$(http_post /request "{\"user_id\":\"$u\",\"payload\":{}}")
retry=$(hdr Retry-After)
body=$(cat "$BODY_FILE")
if [[ "$code" == "429" && -n "$retry" ]] && echo "$body" | grep -q 'rate limit exceeded'; then
  pass "429 with Retry-After=$retry and error body"
else
  fail "code=$code retry='$retry' body=$body"
fi

# ---------- 5. concurrency correctness --------------------------------------
section "concurrent: 20 parallel → exactly 5 accepted"
u="cc-$RUN_ID"
tmpdir=$(mktemp -d)
for i in $(seq 1 20); do
  (curl -s -o /dev/null -w "%{http_code}\n" \
    -X POST -H "Content-Type: application/json" \
    -d "{\"user_id\":\"$u\",\"payload\":{\"i\":$i}}" \
    "$BASE_URL/request" > "$tmpdir/$i") &
done
wait
results=$(cat "$tmpdir"/*)
rm -rf "$tmpdir"
accepted=$(echo "$results" | grep -c '^202$' || true)
rejected=$(echo "$results" | grep -c '^429$' || true)
info "202=$accepted  429=$rejected"
if [[ "$accepted" == "5" && "$rejected" == "15" ]]; then
  pass "exactly 5 succeeded under 20-way concurrency"
else
  fail "expected 5×202 + 15×429, got ${accepted}×202 + ${rejected}×429"
fi

# ---------- 6. per-user isolation -------------------------------------------
section "per-user budgets are independent"
ua="iso-a-$RUN_ID"; ub="iso-b-$RUN_ID"
for i in 1 2 3 4 5; do
  http_post /request "{\"user_id\":\"$ua\",\"payload\":{\"i\":$i}}" > /dev/null
done
# user A exhausted
code_a=$(http_post /request "{\"user_id\":\"$ua\",\"payload\":{}}")
# user B should still be fresh
code_b=$(http_post /request "{\"user_id\":\"$ub\",\"payload\":{}}")
if [[ "$code_a" == "429" && "$code_b" == "202" ]]; then
  pass "user A exhausted (429), user B unaffected (202)"
else
  fail "user A=$code_a user B=$code_b (expected 429, 202)"
fi

# ---------- 7. GET /stats shape --------------------------------------------
section "GET /stats returns per-user counters"
u="st-$RUN_ID"
http_post /request "{\"user_id\":\"$u\",\"payload\":{\"k\":\"v\"}}" > /dev/null
sleep 1  # let async writer flush to Postgres
code=$(http_get "/stats?user_id=$u")
body=$(cat "$BODY_FILE")
if [[ "$code" == "200" ]] \
  && echo "$body" | grep -q '"current_limit_remaining"' \
  && echo "$body" | grep -q '"requests_last_minute"' \
  && echo "$body" | grep -q '"total_requests"'; then
  pass "200 with expected counters"
  info "body: $body"
else
  fail "code=$code body=$body"
fi

# ---------- 8. validation errors -------------------------------------------
section "validation: POST /request missing user_id → 400"
code=$(http_post /request '{"payload":{"x":1}}')
[[ "$code" == "400" ]] && pass "400 Bad Request" || fail "got $code"

section "validation: GET /stats missing user_id → 400"
code=$(http_get "/stats")
[[ "$code" == "400" ]] && pass "400 Bad Request" || fail "got $code"

# ---------- 9. strategies differ per route ---------------------------------
section "per-route strategies: /request=sliding_window, /stats=fixed_window"
u="str-$RUN_ID"
http_post /request "{\"user_id\":\"$u\",\"payload\":{}}" > /dev/null
http_get "/stats?user_id=$u" > /dev/null
body=$(cat "$BODY_FILE")
# /stats body reports the strategy of the write limiter it peeks
if echo "$body" | grep -q '"strategy":"sliding_window"'; then
  pass "/stats reports write strategy = sliding_window"
else
  fail "body: $body"
fi

# ---------- summary ---------------------------------------------------------
printf "\n%s %d passed %s / %s %d failed %s\n" \
  "$green" "$PASS" "$nc" "$red" "$FAIL" "$nc"
[[ "$FAIL" == "0" ]]
