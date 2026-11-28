// Independent create-payment smoke entry.
//
// Default: 2 RPS for 5 seconds, adjustable through the same RATE/DURATION/
// PRE_VUS/MAX_VUS interface as run.js. It always targets an explicit fixed
// loopback URL and must be pointed at an isolated mock app, never a shared or
// formal environment.
//
// Required environment:
//   BASE_URL=http://127.0.0.1:<port>   fixed loopback mock app
//   PERF_API_KEY=<value>               credential injected via environment only
//   SMOKE_ORDER_PREFIX=SMK...          independent order prefix, SMK namespace
//
// Optional environment:
//   RATE=2                             requests per second, 1..400
//   DURATION=5s                        whole seconds or <n>s, 1..30
//   PRE_VUS=4                          1..128, <= MAX_VUS
//   MAX_VUS=8                          1..128
//   SMOKE_SUMMARY_PATH=payment-create-smoke-summary.json
//
// Example; the credential comes from the environment, not argv:
//   export PERF_API_KEY='<mock-key>'
//   k6 run --quiet \
//     -e BASE_URL=http://127.0.0.1:18080 \
//     -e SMOKE_ORDER_PREFIX=SMK20261127A \
//     tests/benchmark/k6/smoke.js
//
// This entry is not a formal benchmark and never writes the formal summary
// path or uses the formal ORDER_PREFIX.

import {
  assertIndependentRuntime,
  describeIndependentConfig,
  independentSummaryMetadata,
  resolveIndependentConfig,
} from './lib/config.js';
import {
  createPaymentIteration,
  strictCreatePaymentThresholds,
} from './flows/create-payment.js';

const config = resolveIndependentConfig({
  mode: 'independent-smoke',
  flow: 'create-payment',
  profile: 'smoke',
  stage: 'independent-smoke',
  trial: false,
  prefixEnv: 'SMOKE_ORDER_PREFIX',
  prefixNamespace: 'SMK',
  summaryEnv: 'SMOKE_SUMMARY_PATH',
  defaultSummaryPath: 'payment-create-smoke-summary.json',
  defaultRate: 2,
  defaultDurationS: 5,
  defaultPreVus: 4,
  defaultMaxVus: 8,
});

export const options = {
  scenarios: {
    [config.stage]: {
      executor: 'constant-arrival-rate',
      rate: config.rate,
      timeUnit: '1s',
      duration: config.duration,
      preAllocatedVUs: config.preVus,
      maxVUs: config.maxVus,
      gracefulStop: '10s',
    },
  },
  thresholds: strictCreatePaymentThresholds(),
  noConnectionReuse: false,
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

export function setup() {
  assertIndependentRuntime(config);
  console.log(describeIndependentConfig(config));
}

export default function () {
  createPaymentIteration(config);
}

export function handleSummary(data) {
  data.payment_hub_independent_run = independentSummaryMetadata(config);
  return {
    [config.summaryPath]: JSON.stringify(data, null, 2) + '\n',
  };
}
