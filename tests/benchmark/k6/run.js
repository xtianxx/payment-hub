// Independent create-payment short-trial entry (baseline-shaped steady load).
//
// This is not a formal benchmark. It requires the explicit TRIAL=1 flag and
// only implements the currently available flow/profile:
//   FLOW=create-payment   (only implemented flow)
//   PROFILE=steady        (only implemented trial profile)
// Baseline/Stress/Spike/Soak are deliberately rejected until implemented.
//
// Required environment:
//   TRIAL=1                            explicit short-trial acknowledgment
//   BASE_URL=http://127.0.0.1:<port>   fixed loopback mock app
//   PERF_API_KEY=<value>               credential injected via environment only
//   TRIAL_ORDER_PREFIX=TRL...          independent order prefix, TRL namespace
//
// Optional environment:
//   RATE=10                            requests per second, 1..400
//   DURATION=15s                       whole seconds or <n>s, 1..30
//   PRE_VUS=4                          1..128, <= MAX_VUS
//   MAX_VUS=8                          1..128
//   TRIAL_SUMMARY_PATH=payment-create-steady-trial-summary.json
//
// Examples:
//   # default short trial; the credential comes from the environment, not argv
//   export PERF_API_KEY='<mock-key>'
//   k6 run --quiet -e TRIAL=1 \
//     -e BASE_URL=http://127.0.0.1:18080 \
//     -e TRIAL_ORDER_PREFIX=TRL20261127A \
//     tests/benchmark/k6/run.js
//
//   # short trial at the formal 200 RPS rate
//   k6 run --quiet -e TRIAL=1 -e RATE=200 -e DURATION=10s \
//     -e PRE_VUS=128 -e MAX_VUS=128 \
//     -e BASE_URL=http://127.0.0.1:18080 \
//     -e TRIAL_ORDER_PREFIX=TRL20261127B \
//     tests/benchmark/k6/run.js
//
// This entry never writes the formal summary path, never uses the formal
// ORDER_PREFIX, and never claims to be a formal result.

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

const FLOW = (__ENV.FLOW || 'create-payment').toLowerCase();
const PROFILE = (__ENV.PROFILE || 'steady').toLowerCase();

const SUPPORTED_FLOWS = ['create-payment'];
const SUPPORTED_PROFILES = ['steady'];

const config = resolveIndependentConfig({
  mode: 'short-trial',
  flow: FLOW,
  profile: PROFILE,
  stage: 'steady-trial',
  trial: true,
  prefixEnv: 'TRIAL_ORDER_PREFIX',
  prefixNamespace: 'TRL',
  summaryEnv: 'TRIAL_SUMMARY_PATH',
  defaultSummaryPath: 'payment-create-steady-trial-summary.json',
  defaultRate: 10,
  defaultDurationS: 15,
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
  if (__ENV.TRIAL !== '1') {
    throw new Error(
      'TRIAL=1 is required: run.js only executes an explicit short trial and ' +
      'must not be presented as a formal benchmark',
    );
  }
  if (SUPPORTED_FLOWS.indexOf(FLOW) === -1) {
    throw new Error(
      `FLOW=${FLOW} is not implemented; supported flows: ${SUPPORTED_FLOWS.join(', ')}`,
    );
  }
  if (SUPPORTED_PROFILES.indexOf(PROFILE) === -1) {
    throw new Error(
      `PROFILE=${PROFILE} is not implemented; supported profiles: ` +
      `${SUPPORTED_PROFILES.join(', ')} (baseline/stress/spike/soak are future work)`,
    );
  }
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
