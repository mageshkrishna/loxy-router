#!/usr/bin/env bash
# Local A/B of prefix routing on llm-d-inference-sim (no GPU, no cluster):
# 3 simulated vLLM servers with small KV caches and per-token prefill cost,
# LoxyRouter in hash mode (estimated) vs kv_events mode (exact).
#
#   SIM=/path/to/llm-d-inference-sim ./run.sh
set -uo pipefail
cd "$(dirname "$0")"
SIM=${SIM:?set SIM to an llm-d-inference-sim binary}
ROOT=$(cd ../.. && pwd)
WORK=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true; wait 2>/dev/null || true; rm -rf "$WORK"' EXIT

(cd "$ROOT" && go build -o "$WORK/loxy" .)

N=${N:-3}
SIMPIDS=()
start_sims() {
  SIMPIDS=()
  for i in $(seq 0 $((N-1))); do
    POD_IP=127.0.0.1 "$SIM" --model sim --max-model-len 16384 --port $((8100+i)) --mode random \
      --enable-kvcache --kv-cache-size "${KV_BLOCKS:-150}" --block-size 16 \
      --zmq-endpoint "tcp://*:$((5600+i))" --event-batch-size 1 \
      --max-num-seqs 4 --latency-calculator per-token \
      --prefill-overhead 5ms --prefill-time-per-token "${PREFILL_US:-400}us" \
      --inter-token-latency 5ms >>"$WORK/sim$i.log" 2>&1 &
    SIMPIDS+=($!)
  done
  for i in $(seq 0 $((N-1))); do
    for _ in $(seq 50); do curl -sf localhost:$((8100+i))/health >/dev/null 2>&1 && break; sleep 0.2; done
  done
}
hit_rates() {
  for i in $(seq 0 $((N-1))); do
    curl -s localhost:$((8100+i))/metrics | awk '/^vllm:prefix_cache_hits_total/{h+=$2} /^vllm:prefix_cache_queries_total/{q+=$2} END{if(q>0) printf "%.2f ", h/q; else printf "n/a "}'
  done
  echo
}

backends() {
  for i in $(seq 0 $((N-1))); do
    cat <<YAML
  - name: sim$i
    url: http://127.0.0.1:$((8100+i))
    type: vllm
    models: [sim]
    max_concurrent: 4
    kv_events_endpoint: tcp://127.0.0.1:$((5600+i))
YAML
  done
}

run_mode() { # $1 = hash|exact, $2 = seed
  start_sims
  local kv=false; [ "$1" = exact ] && kv=true
  { echo "listen: 127.0.0.1:8080"; echo "kv_events: {enabled: $kv}";
    echo "polling: {health_ms: 500, scrape_ms: 500}"; echo "backends:"; backends; } >"$WORK/$1.yaml"
  "$WORK/loxy" -config "$WORK/$1.yaml" >"$WORK/loxy-$1.log" 2>&1 &
  local pid=$!
  for _ in $(seq 50); do curl -sf localhost:8080/health >/dev/null 2>&1 && break; sleep 0.2; done
  sleep 2
  # Reset caches between modes: restart is heavy, so warm with a different seed instead.
  python3 workload.py --requests "${REQS:-400}" --concurrency "${CONC:-8}" --seed "$2" | tail -1 | sed "s/^/$1 /"
  curl -s localhost:8080/metrics | grep -E 'route_decisions_total\{reason="(kvcache|prefix|score)"|kv_index_blocks' | sed "s/^/  /"
  printf '  per-sim prefix cache hit rate: '; hit_rates
  kill $pid "${SIMPIDS[@]}"; wait $pid "${SIMPIDS[@]}" 2>/dev/null || true
  sleep 1
}

run_mode hash "${SEED:-11}"
run_mode exact "${SEED:-11}"
