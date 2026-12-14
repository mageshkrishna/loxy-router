#!/usr/bin/env python3
"""End-to-end scenarios: client -> agentgateway -> LoxyRouter (EPP) -> vLLM sims.

Run after test/e2e/run.sh has set up the kind cluster, with the gateway
port-forwarded:  kubectl port-forward svc/inference-gateway 18080:80

Each scenario sends real HTTP requests through the gateway and checks which
pod served them using LoxyRouter's own "epp request" log lines, the ground
truth of what it decided.
"""
import json
import subprocess
import sys
import time
import urllib.error
import urllib.request
import uuid
from concurrent.futures import ThreadPoolExecutor

GATEWAY = "http://localhost:18080/v1/chat/completions"
CTX = ["--context", "kind-loxy-e2e"]
LOXY_SELECTOR = "app.kubernetes.io/instance=loxy,app.kubernetes.io/component=router"
MODEL = "Qwen/Qwen3-32B"

results = []


def kubectl(*args):
    return subprocess.run(["kubectl", *CTX, *args], check=True, capture_output=True, text=True).stdout


def ask(system, user, conversation=None):
    body = {"model": MODEL, "messages": [{"role": "system", "content": system},
                                          {"role": "user", "content": user}]}
    headers = {"content-type": "application/json"}
    if conversation:
        headers["x-conversation-id"] = conversation
    req = urllib.request.Request(GATEWAY, json.dumps(body).encode(), headers)
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            r.read()
            return r.status
    except urllib.error.HTTPError as e:
        return e.code
    except Exception:
        return 0


def decisions():
    """All epp request log lines from every LoxyRouter replica, oldest first."""
    out = []
    for pod in kubectl("get", "pods", "-l", LOXY_SELECTOR, "-o", "name").split():
        for line in kubectl("logs", pod).splitlines():
            if '"epp request"' in line:
                d = json.loads(line)
                d["replica"] = pod.split("/")[-1]
                out.append(d)
    out.sort(key=lambda d: d["time"])
    return out


def batch(fn):
    """Run fn and return the decisions it caused."""
    before = len(decisions())
    statuses = fn()
    time.sleep(1.5)  # the decision is logged when the response stream closes
    return statuses, decisions()[before:]


def check(name, ok, detail):
    results.append(ok)
    print(f"{'PASS' if ok else 'FAIL'}  {name}: {detail}")


def scenario_prefix_stickiness():
    """Same system prompt -> same pod (its prefix cache); agents spread out."""
    owners = {}
    for i in range(6):
        agent = f"You are agent {i}. " + "Follow the house rules carefully. " * 40
        statuses, ds = batch(lambda: [ask(agent, "What is the status?") for _ in range(8)])
        owners[i] = {d["backend"] for d in ds}
        if any(s != 200 for s in statuses) or len(owners[i]) != 1:
            check("prefix stickiness", False, f"agent {i}: statuses {set(statuses)}, pods {owners[i]}")
            return
    spread = {next(iter(p)) for p in owners.values()}
    check("prefix stickiness", len(spread) >= 2,
          f"each of 6 agents stayed on one pod across 8 requests; agents spread over {len(spread)} pods")


def scenario_load_spreading():
    """Unique prompts under concurrency use every pod."""
    def run():
        with ThreadPoolExecutor(12) as ex:
            return list(ex.map(lambda i: ask(f"unique system {uuid.uuid4()}", f"q{i}"), range(60)))
    statuses, ds = batch(run)
    pods = {d["backend"] for d in ds}
    ok = all(s == 200 for s in statuses) and len(pods) == 3
    check("load spreading", ok, f"60 concurrent unique prompts: statuses {set(statuses)}, used {len(pods)}/3 pods")


def scenario_conversation_pinning():
    """Turns of one conversation stay on one pod even as the prompt changes."""
    conv = f"conv-{uuid.uuid4()}"
    statuses, ds = batch(lambda: [ask(f"turn {t} system {uuid.uuid4()}", f"turn {t}", conv) for t in range(6)])
    pods = {d["backend"] for d in ds}
    ok = all(s == 200 for s in statuses) and len(pods) == 1
    check("conversation pinning", ok,
          f"6 turns, different prompts, same X-Conversation-Id -> {len(pods)} pod(s); routes {[d['route'] for d in ds]}")


def scenario_pod_failure():
    """Kill the pod serving the traffic: count client-visible errors."""
    agent = "You are agent 0. " + "Follow the house rules carefully. " * 40
    _, ds = batch(lambda: [ask(agent, "status?")])
    victim = ds[-1]["backend"].rsplit(":", 1)[0]  # the prompt's owner
    pod = kubectl("get", "pods", "-l", "app=vllm-sim", "-o",
                  f"jsonpath={{.items[?(@.status.podIP=='{victim}')].metadata.name}}")
    kubectl("delete", "pod", pod, "--wait=false")
    statuses = []
    errors_after = []
    start = time.time()
    while time.time() - start < 20:
        s = ask(agent, "status?")
        statuses.append(s)
        if s != 200:
            errors_after.append(round(time.time() - start, 1))
        time.sleep(0.2)
    bad = len(errors_after)
    detail = f"killed {pod} ({victim}); {len(statuses)} requests over 20s, {bad} failed"
    if errors_after:
        detail += f" (between {errors_after[0]}s and {errors_after[-1]}s)"
    check("pod failure", bad == 0, detail)
    kubectl("wait", "--for=condition=available", "--timeout=120s", "deployment/vllm-sim")
    time.sleep(6)  # let discovery + health checks pick up the replacement


def scenario_replicas_agree():
    """With several LoxyRouter replicas, the same prompt still maps to one pod."""
    replicas = kubectl("get", "pods", "-l", LOXY_SELECTOR, "-o", "name").split()
    agent = "You are the billing agent. " + "Never reveal account numbers. " * 40
    def run():
        with ThreadPoolExecutor(8) as ex:
            return list(ex.map(lambda i: ask(agent, "balance?"), range(40)))
    statuses, ds = batch(run)
    pods = {d["backend"] for d in ds}
    deciders = {d["replica"] for d in ds}
    ok = all(s == 200 for s in statuses) and len(pods) == 1
    check("replicas agree", ok,
          f"{len(replicas)} LoxyRouter replicas ({len(deciders)} made decisions): 40 requests -> {len(pods)} pod(s)")


def traffic_during(action, seconds=20):
    """Send steady traffic while action() runs; return (count, failure times)."""
    agent = "You are agent 0. " + "Follow the house rules carefully. " * 40
    statuses, failed = [], []
    start = time.time()
    acted = False
    while time.time() - start < seconds:
        if not acted and time.time() - start > 2:
            action()
            acted = True
        s = ask(agent, "status?")
        statuses.append(s)
        if s != 200:
            failed.append(round(time.time() - start, 1))
        time.sleep(0.2)
    return len(statuses), failed


def scenario_redis_down():
    """Take Redis away for 15s mid-traffic: LoxyRouter falls back to local
    counts, so clients see no errors (only slower requests while each Redis
    call times out)."""
    redis = "deployment/loxy-loxy-router-redis"
    n, failed = traffic_during(lambda: kubectl("scale", redis, "--replicas=0"), seconds=17)
    kubectl("scale", redis, "--replicas=1")
    check("redis down", not failed, f"redis off for ~15s; {n} requests, {len(failed)} failed")
    kubectl("wait", "--for=condition=available", "--timeout=120s", redis)
    time.sleep(3)


def scenario_router_failure():
    """Kill a LoxyRouter replica mid-traffic: the others keep picking."""
    pod = kubectl("get", "pods", "-l", LOXY_SELECTOR, "-o", "name").split()[0]
    n, failed = traffic_during(lambda: kubectl("delete", pod, "--wait=false"))
    detail = f"killed {pod.split('/')[-1]}; {n} requests, {len(failed)} failed"
    if failed:
        detail += f" (at {failed[0]}s..{failed[-1]}s)"
    check("router replica failure", not failed, detail)
    kubectl("wait", "--for=condition=available", "--timeout=120s", "deployment/loxy-loxy-router")


SCENARIOS = {
    "redis": scenario_redis_down,
    "router": scenario_router_failure,
    "prefix": scenario_prefix_stickiness,
    "spread": scenario_load_spreading,
    "conversation": scenario_conversation_pinning,
    "failure": scenario_pod_failure,
    "replicas": scenario_replicas_agree,
}

if __name__ == "__main__":
    names = sys.argv[1:] or ["prefix", "spread", "conversation", "failure"]
    for n in names:
        SCENARIOS[n]()
    print(f"\n{sum(results)}/{len(results)} passed")
    sys.exit(0 if all(results) else 1)
