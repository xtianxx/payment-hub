// Independent create-payment stress-ladder entry.
//
// This is not a formal benchmark and does not replace
// tests/benchmark/run_payment_create.py. It runs one k6 process against one
// fixed loopback application/database for the whole ladder:
//
//   stress200 60s
//     -> transition200to250 5s (ramping)
//   stress250 60s
//     -> transition250to300 5s
//   stress300 60s
//     -> transition300to350 5s
//   stress350 60s
//     -> transition350to400 5s
//   stress400 60s
//     -> transition400to200 5s (continuous recovery transition)
//   recovery200 60s
//
// Steady stages and transitions are separate scenarios with separate order
// prefixes, metric families, and UTC windows. Transition samples never enter a
// steady stage's P95/P99. A tail iteration stays with the scenario that
// started it; only short overlap between adjacent scenarios is allowed.
//
// Required environment:
//   STRESS=1                            explicit stress-ladder acknowledgment
//   BASE_URL=http://127.0.0.1:<port>    fixed loopback app/db
//   PERF_API_KEY=<value>                credential injected via environment only
//   STRESS_ORDER_PREFIX=STR...          independent STR namespace prefix
//
// Optional environment:
//   STRESS_RATES=200,250,300,350,400    1..5 strictly increasing, each 1..400
//   STRESS_RECOVERY_RATE=200            1..400
//   STRESS_DURATION=60                  1..180 seconds per steady stage
//   STRESS_RECOVERY_DURATION=60         1..180 seconds
//   STRESS_TRANSITION_DURATION=5        1..30 seconds per ramp transition
//   STRESS_GRACEFUL_STOP=2              1..10 seconds per stage
//   STRESS_STAGE_GAP=0                  0..30 seconds; 0 keeps the ladder continuous
//   PRE_VUS=128                         1..128 per scenario
//   MAX_VUS=128                         1..128 per scenario
//   STRESS_SUMMARY_PATH=payment-create-stress-summary.json
//
// Examples:
//   export PERF_API_KEY='<mock-key>'
//   k6 run --quiet -e STRESS=1 \
//     -e BASE_URL=http://127.0.0.1:18080 \
//     -e STRESS_ORDER_PREFIX=STR20261128A \
//     tests/benchmark/k6/stress.js
//
//   # short local controlled check, not a real ladder
//   k6 run --quiet -e STRESS=1 -e STRESS_RATES=20,25 \
//     -e STRESS_RECOVERY_RATE=10 -e STRESS_DURATION=2 \
//     -e STRESS_TRANSITION_DURATION=2 -e STRESS_GRACEFUL_STOP=1 \
//     -e PRE_VUS=8 -e MAX_VUS=16 \
//     -e BASE_URL=http://127.0.0.1:18080 \
//     -e STRESS_ORDER_PREFIX=STRTESTA \
//     tests/benchmark/k6/stress.js

import exec from 'k6/execution';

import {
  assertStressRuntime,
  beginStressIteration,
  buildStressSummary,
  createStressStageMetrics,
  createStressThresholds,
  describeStressConfig,
  finishStressIteration,
  recordStressOutcome,
  renderStressText,
  resolveStressConfig,
} from './lib/stress.js';
import { createPaymentIteration } from './flows/create-payment.js';

const config = resolveStressConfig();
const stageMetrics = createStressStageMetrics(config);

function scenarioOptions(stage) {
  if (stage.kind === 'ramp') {
    return {
      executor: 'ramping-arrival-rate',
      startRate: stage.fromRate,
      timeUnit: '1s',
      stages: [{ target: stage.toRate, duration: `${stage.durationS}s` }],
      preAllocatedVUs: config.preVus,
      maxVUs: config.maxVus,
      gracefulStop: `${config.gracefulStopS}s`,
    };
  }
  return {
    executor: 'constant-arrival-rate',
    rate: stage.rate,
    timeUnit: '1s',
    duration: `${stage.durationS}s`,
    preAllocatedVUs: config.preVus,
    maxVUs: config.maxVus,
    gracefulStop: `${config.gracefulStopS}s`,
  };
}

const scenarios = {};
for (let index = 0; index < config.stages.length; index += 1) {
  const stage = config.stages[index];
  scenarios[stage.name] = Object.assign(
    { startTime: `${stage.startTimeS}s` },
    scenarioOptions(stage),
  );
}

export const options = {
  scenarios: scenarios,
  thresholds: createStressThresholds(config),
  noConnectionReuse: false,
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

export function setup() {
  assertStressRuntime(config);
  console.log(describeStressConfig(config));
  return {
    run_started_epoch_ms: Date.now(),
    run_id: config.basePrefix,
    base_url: config.baseUrl,
    stage_plan: config.stages.map((stage) => ({
      stage: stage.name,
      kind: stage.kind,
      phase: stage.phase,
      from_rps: stage.fromRate,
      to_rps: stage.toRate,
      start_offset_s: stage.startTimeS,
      duration_s: stage.durationS,
      order_prefix: stage.orderPrefix,
    })),
  };
}

export default function () {
  const scenarioName = exec.scenario.name;
  const stage = config.stagesByName[scenarioName];
  const metrics = stageMetrics[scenarioName];
  if (!stage || !metrics) {
    throw new Error(`unexpected stress scenario ${scenarioName}`);
  }

  beginStressIteration(metrics);
  let outcome = null;
  try {
    outcome = createPaymentIteration({
      baseUrl: config.baseUrl,
      apiKey: config.apiKey,
      stage: stage.name,
      orderPrefix: stage.orderPrefix,
    });
    metrics.iterationsCompleted.add(1);
    recordStressOutcome(metrics, outcome);
  } finally {
    // If k6 interrupts an in-flight iteration, this may not run; the missing
    // completion is retained as incomplete/error evidence in the summary.
    finishStressIteration(metrics, Date.now());
  }
}

export function handleSummary(data) {
  const stress = buildStressSummary(data, config);
  data.payment_hub_stress_run = stress;
  const stagesPath = `${config.summaryPath}.stages.json`;
  return {
    [config.summaryPath]: JSON.stringify(data, null, 2) + '\n',
    [stagesPath]: JSON.stringify(stress, null, 2) + '\n',
    stdout: renderStressText(stress),
  };
}
