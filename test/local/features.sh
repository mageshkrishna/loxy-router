#!/usr/bin/env bash
# Integration checks on llm-d-inference-sim for P/D, LoRA and tenant fairness.
#   SIM=/path/to/llm-d-inference-sim ./features.sh
set -uo pipefail
cd "$(dirname "$0")"
SIM=${SIM:?set SIM to an llm-d-inference-sim binary}
ROOT=$(cd ../.. && pwd)
WORK=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null; wait 2>/dev/null; rm -rf "$WORK"' EXIT
(cd "$ROOT" && go build -o "$WORK/loxy" .)
fail=0
check() { if eval "$2"; then echo "  PASS $1"; else echo "  FAIL $1"; fail=1; fi; }
sim() { POD_IP=127.0.0.1 "$SIM" --model base --max-model-len 8192 "$@" >>"$WORK/sim.log" 2>&1 & }
up() { for _ in $(seq 50); do curl -sf "$1" >/dev/null 2>&1 && return; sleep 0.2; done; }
router() { "$WORK/loxy" -config "$1" >"$WORK/loxy.log" 2>&1 & RPID=$!; up localhost:8080/health; sleep 1.5; }
stop() { kill $(jobs -p) 2>/dev/null; wait 2>/dev/null; sleep 0.5; }
chat() { curl -s -o /dev/null -w "%{http_code}" localhost:8080/v1/chat/completions -H "Content-Type: application/json" "$@"; }

echo "== prefill/decode disaggregation"
sim --port 8100 --max-num-seqs 4; sim --port 8101 --max-num-seqs 4
up localhost:8100/health; up localhost:8101/health
cat >"$WORK/pd.yaml" <<YAML
listen: 127.0.0.1:8080
polling: {health_ms: 500, scrape_ms: 500}
backends:
  - {name: prefill0, url: "http://127.0.0.1:8100", type: vllm, models: [base], role: prefill}
  - {name: decode0,  url: "http://127.0.0.1:8101", type: vllm, models: [base], role: decode}
YAML
router "$WORK/pd.yaml"
ok=0; for i in $(seq 20); do [ "$(chat -d "{\"model\":\"base\",\"messages\":[{\"role\":\"user\",\"content\":\"q $i\"}],\"max_tokens\":20,\"stream\":true}")" = 200 ] && ok=$((ok+1)); done
pd=$(curl -s localhost:8080/metrics | awk -F' ' '/scheduler_pd_requests_total\{outcome="disaggregated"\}/{print $2}')
pre=$(curl -s localhost:8100/metrics | awk '/^vllm:request_success_total/{s+=$2} END{print s+0}')
dec=$(curl -s localhost:8101/metrics | awk '/^vllm:request_success_total/{s+=$2} END{print s+0}')
echo "  ok=$ok disaggregated=$pd prefill-served=$pre decode-served=$dec"
check "all 20 requests answered" '[ "$ok" = 20 ]'
check "every request ran both phases" '[ "$pd" = 20 ] && [ "$pre" = 20 ] && [ "$dec" = 20 ]'
stop

echo "== LoRA-aware routing"
for p in 8100 8101; do
  POD_IP=127.0.0.1 "$SIM" --model base --max-model-len 8192 --port $p --max-num-seqs 8 --max-loras 1 \
    --lora-modules '{"name":"sql","path":"/a","base_model_name":"base"}' '{"name":"fin","path":"/b","base_model_name":"base"}' \
    --inter-token-latency 20ms >>"$WORK/sim.log" 2>&1 &
done
up localhost:8100/health; up localhost:8101/health
cat >"$WORK/lora.yaml" <<YAML
listen: 127.0.0.1:8080
polling: {health_ms: 500, scrape_ms: 200}
prefix_routing: {disabled: true}
backends:
  - {name: a, url: "http://127.0.0.1:8100", type: vllm, max_concurrent: 8}
  - {name: b, url: "http://127.0.0.1:8101", type: vllm, max_concurrent: 8}
YAML
router "$WORK/lora.yaml"
# Two adapters, steady concurrent traffic: each pod has 1 adapter slot, so the
# good outcome is one adapter per pod (no swapping).
CLIENTS=()
for a in sql fin; do
  for w in 1 2 3; do
    ( for i in $(seq 12); do chat -d "{\"model\":\"$a\",\"messages\":[{\"role\":\"user\",\"content\":\"$a $w $i\"}],\"max_tokens\":15}" >/dev/null; done ) &
    CLIENTS+=($!)
  done
done
wait "${CLIENTS[@]}"
purity=$(python3 - "$WORK/loxy.log" <<'PY'
import json, sys, collections
c = collections.defaultdict(collections.Counter)
for line in open(sys.argv[1]):
    try: e = json.loads(line)
    except ValueError: continue
    if e.get("msg") == "request":
        c[e["backend"]][e["model"].replace(":latest", "")] += 1
for pod, n in sorted(c.items()):
    print("  pod %s: %s" % (pod, dict(n)), file=sys.stderr)
print("%.2f" % min((max(n.values()) / sum(n.values()) for n in c.values()), default=0))
PY
)
echo "  worst pod purity: $purity (1.00 = each pod serves one adapter)"
check "adapters kept apart (purity >= 0.75)" 'awk "BEGIN{exit !($purity >= 0.75)}"'
stop

echo "== tenant fairness"
sim --port 8100 --max-num-seqs 2 --inter-token-latency 20ms
up localhost:8100/health
cat >"$WORK/fair.yaml" <<YAML
listen: 127.0.0.1:8080
polling: {health_ms: 500, scrape_ms: 500}
backends:
  - {name: s, url: "http://127.0.0.1:8100", type: vllm, max_concurrent: 2}
YAML
router "$WORK/fair.yaml"
run_pair() { # $1 = tenant header for the light user
  ( for w in $(seq 16); do ( for i in $(seq 6); do chat -H "X-Tenant: heavy" -d '{"model":"base","messages":[{"role":"user","content":"bulk"}],"max_tokens":10}' >/dev/null; done ) & done; wait ) &
  local heavy=$!
  sleep 0.5
  python3 - "$1" <<'PY'
import json, sys, time, urllib.request, statistics
lat = []
for i in range(8):
    req = urllib.request.Request("http://127.0.0.1:8080/v1/chat/completions",
        data=json.dumps({"model": "base", "messages": [{"role": "user", "content": "hi"}], "max_tokens": 10}).encode(),
        headers={"Content-Type": "application/json", "X-Tenant": sys.argv[1]})
    t = time.perf_counter(); urllib.request.urlopen(req, timeout=120).read(); lat.append(time.perf_counter() - t)
print(round(statistics.median(lat) * 1000))
PY
  wait $heavy
}
same=$(run_pair heavy)
fair=$(run_pair light)
echo "  light user's median latency while heavy floods: same tenant (FIFO) ${same} ms, own tenant ${fair} ms"
check "fair queuing cuts the light user's wait at least 2x" '[ $((same)) -ge $((fair*2)) ]'
stop

exit $fail
