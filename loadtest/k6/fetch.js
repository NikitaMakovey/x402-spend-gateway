// k6 load test of the gateway's POST /v1/fetch: every iteration is one paid
// request (402 -> policy + ledger hold -> sign -> paid retry -> 200) against
// the demo seller and the mock facilitator started by loadtest/loadenv.
//
//   SCENARIO=many  every VU pays as its own agent (VU i -> agent i - 1; the
//                  env must have at least VUS agents), so no agent ever
//                  has two requests in flight: how the gateway scales
//                  across agents and wallets.
//   SCENARIO=one   every VU pays as the same agent: its reservations
//                  serialize on the per-agent budget row lock (SELECT ...
//                  FOR UPDATE), the wallet's advisory lock and the balance
//                  read under it, so this measures the per-agent ceiling.
//
// Closed loop: each VU sends its next request when the previous one is
// answered (constant-vus), so req/s ≈ VUS / mean latency; compare runs at
// several VUS (`make load` with LOAD_VUS="8 16 32 64") to find the knee.
//
// Environment: ENV_FILE (loadenv's env.json), VUS (default 32),
// DURATION (default 60s), GATEWAY_URL (overrides env.json, e.g.
// http://host.docker.internal:18080 from a container), WARMUP=1 for the
// unmeasured warm-up run `make load` does first (pool and keep-alive
// connections opened; its own idempotency keys). The end-of-test summary
// prints http_req_duration med (p50), p(95), p(99) and http_reqs (req/s);
// `make load` also exports it as JSON (--summary-export).
import http from 'k6/http';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

const env = JSON.parse(open(__ENV.ENV_FILE || '../out/env.json'));
const scenario = __ENV.SCENARIO || 'many';
const gateway = __ENV.GATEWAY_URL || env.gateway_url;
const vus = parseInt(__ENV.VUS || '32', 10);
const phase = __ENV.WARMUP ? 'warmup' : 'measured';
if (scenario !== 'many' && scenario !== 'one') {
  throw new Error(`SCENARIO must be many or one, got ${scenario}`);
}
if (scenario === 'many' && env.agent_keys.length < vus) {
  throw new Error(`many: ${vus} VUs need at least ${vus} agents, env has ${env.agent_keys.length}`);
}

const paid = new Counter('paid_requests');

export const options = {
  scenarios: {
    [scenario]: {
      executor: 'constant-vus',
      vus,
      duration: __ENV.DURATION || '60s',
      gracefulStop: '10s',
    },
  },
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
  thresholds: {
    // Every request must be paid and answered: any error fails the run.
    checks: ['rate==1'],
    http_req_failed: ['rate==0'],
  },
  tags: { scenario, phase },
};

const body = JSON.stringify({ url: env.seller_url });

export default function () {
  const key = scenario === 'one' ? env.agent_keys[0] : env.agent_keys[__VU - 1];
  const res = http.post(`${gateway}/v1/fetch`, body, {
    headers: {
      'Content-Type': 'application/json',
      Authorization: `Bearer ${key}`,
      'Idempotency-Key': `k6-${env.run_id}-${phase}-${scenario}-${__VU}-${__ITER}`,
    },
    tags: { name: 'POST /v1/fetch' },
  });
  const ok = check(res, {
    'status 200': (r) => r.status === 200,
    'paid by the gateway': (r) => !!r.headers['Spendgate-Intent-Id'],
    'seller content': (r) => r.body && r.body.indexOf('paid content') >= 0,
  });
  if (ok) {
    paid.add(1);
  }
}
