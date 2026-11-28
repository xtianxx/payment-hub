// Shared stress-ladder configuration, per-stage metrics, and summary builder.
//
// This module is only used by tests/benchmark/k6/stress.js. It does not change
// the formal entry (tests/benchmark/payment_create.js), the independent
// smoke/trial entries, or tests/benchmark/run_payment_create.py.
//
// The ladder is steady stages connected by short, independent
// ramping-arrival-rate transition scenarios. Transitions have their own
// scenario name, order prefix, and metric family; their HTTP samples are never
// merged into a steady stage's percentiles. A tail iteration stays with the
// scenario that started it, even when it finishes after the next scenario has
// started. Only short overlaps between adjacent scenarios are allowed.
//
// k6 v2.4.0 does expose a true per-scenario drop count when a threshold names
// `dropped_iterations{scenario:NAME}`: handleSummary then contains that
// submetric with an accurate count (including an explicit zero). The summary
// below reports that count and separately reports planned-minus-started arrival
// slots; the latter is not mislabeled as a k6 drop count.

import exec from 'k6/execution';
import { Counter, Rate, Trend } from 'k6/metrics';

import { strictCreatePaymentThresholds } from '../flows/create-payment.js';
import {
  requireApiKey,
  requireLoopbackBaseUrl,
  requireOrderPrefix,
} from './config.js';

export const STRESS_GUARDRAILS = Object.freeze({
  rateMin: 1,
  rateMax: 400,
  durationMinS: 1,
  durationMaxS: 180,
  transitionDurationMinS: 1,
  transitionDurationMaxS: 30,
  stageGapMinS: 0,
  stageGapMaxS: 30,
  gracefulStopMinS: 1,
  gracefulStopMaxS: 10,
  preVusMin: 1,
  maxVusMax: 128,
  maxStressStages: 5,
  startLagToleranceMs: 2000,
  endOverrunToleranceMs: 1000,
  overlapToleranceMs: 500,
  rampTargetToleranceRatio: 0.02,
  rampMinTargetTolerance: 10,
});

export const DEFAULT_STRESS_RATES = Object.freeze([200, 250, 300, 350, 400]);
export const DEFAULT_RECOVERY_RATE = 200;
export const DEFAULT_STRESS_DURATION_S = 60;
export const DEFAULT_RECOVERY_DURATION_S = 60;
export const DEFAULT_TRANSITION_DURATION_S = 5;
export const DEFAULT_STAGE_GAP_S = 0;
export const DEFAULT_GRACEFUL_STOP_S = 2;
export const DEFAULT_PRE_VUS = 128;
export const DEFAULT_MAX_VUS = 128;

const INTEGER_RE = /^[1-9]\d*$/;
const DURATION_RE = /^([1-9]\d*)s?$/;
const NONNEG_DURATION_RE = /^(\d+)s?$/;

function readInteger(envName, fallback, min, max) {
  const raw = __ENV[envName];
  if (raw === undefined || raw === '') {
    return fallback;
  }
  if (!INTEGER_RE.test(raw)) {
    throw new Error(`${envName} must be an integer in [${min}, ${max}]`);
  }
  const value = Number(raw);
  if (!Number.isInteger(value) || value < min || value > max) {
    throw new Error(`${envName} must be an integer in [${min}, ${max}]`);
  }
  return value;
}

function readDuration(envName, fallback, min, max) {
  const raw = __ENV[envName];
  if (raw === undefined || raw === '') {
    return fallback;
  }
  const match = DURATION_RE.exec(raw);
  if (!match) {
    throw new Error(
      `${envName} must be whole seconds such as 60s or 60, in [${min}, ${max}]`,
    );
  }
  const value = Number(match[1]);
  if (value < min || value > max) {
    throw new Error(`${envName} must be in [${min}, ${max}] seconds`);
  }
  return value;
}

function readNonNegativeDuration(envName, fallback, min, max) {
  const raw = __ENV[envName];
  if (raw === undefined || raw === '') {
    return fallback;
  }
  const match = NONNEG_DURATION_RE.exec(raw);
  if (!match) {
    throw new Error(
      `${envName} must be whole seconds such as 0s or 0, in [${min}, ${max}]`,
    );
  }
  const value = Number(match[1]);
  if (value < min || value > max) {
    throw new Error(`${envName} must be in [${min}, ${max}] seconds`);
  }
  return value;
}

function parseStressRates() {
  const raw = __ENV.STRESS_RATES;
  if (raw === undefined || raw === '') {
    return { rates: DEFAULT_STRESS_RATES.slice(), overridden: false };
  }
  const parts = raw.split(',');
  if (parts.length < 1 || parts.length > STRESS_GUARDRAILS.maxStressStages) {
    throw new Error(
      `STRESS_RATES must contain 1..${STRESS_GUARDRAILS.maxStressStages} comma-separated rates`,
    );
  }
  const rates = [];
  for (let index = 0; index < parts.length; index += 1) {
    const part = parts[index];
    if (!INTEGER_RE.test(part)) {
      throw new Error(`STRESS_RATES value ${part} must be a positive integer`);
    }
    const rate = Number(part);
    if (rate < STRESS_GUARDRAILS.rateMin || rate > STRESS_GUARDRAILS.rateMax) {
      throw new Error(
        `STRESS_RATES value ${rate} must be in ` +
        `[${STRESS_GUARDRAILS.rateMin}, ${STRESS_GUARDRAILS.rateMax}]`,
      );
    }
    if (rates.length > 0 && rate <= rates[rates.length - 1]) {
      throw new Error('STRESS_RATES must be strictly increasing and duplicate-free');
    }
    rates.push(rate);
  }
  return { rates, overridden: true };
}

function makeSteadyStage(name, key, phase, rate, durationS, orderToken) {
  const planned = rate * durationS;
  return {
    name,
    key,
    kind: 'steady',
    phase,
    rate,
    fromRate: rate,
    toRate: rate,
    direction: 'flat',
    durationS,
    orderToken,
    plannedIterations: planned,
    targetTolerance: 0,
    targetLower: planned,
    targetUpper: planned + 1,
    targetCheck: 'planned_or_plus_one',
  };
}

function makeTransitionStage(fromRate, toRate, durationS) {
  const planned = Math.round(((fromRate + toRate) / 2) * durationS);
  const tolerance = Math.max(
    STRESS_GUARDRAILS.rampMinTargetTolerance,
    Math.round(planned * STRESS_GUARDRAILS.rampTargetToleranceRatio),
  );
  return {
    name: `transition${fromRate}to${toRate}`,
    key: `t${fromRate}to${toRate}`,
    kind: 'ramp',
    phase: 'transition',
    rate: toRate,
    fromRate,
    toRate,
    direction: toRate > fromRate ? 'up' : 'down',
    durationS,
    orderToken: `T${fromRate}TO${toRate}`,
    plannedIterations: planned,
    targetTolerance: tolerance,
    targetLower: Math.max(0, planned - tolerance),
    targetUpper: planned + tolerance,
    targetCheck: 'ramp_tolerance',
  };
}

// Resolve all non-secret, options-shaping values at module load. This lets k6
// build scenarios and thresholds and keeps `k6 inspect` usable without a
// runtime target. Runtime identity and credentials are checked in setup().
export function resolveStressConfig() {
  const guard = STRESS_GUARDRAILS;
  const ratesInfo = parseStressRates();
  const stressDurationS = readDuration(
    'STRESS_DURATION', DEFAULT_STRESS_DURATION_S,
    guard.durationMinS, guard.durationMaxS,
  );
  const recoveryDurationS = readDuration(
    'STRESS_RECOVERY_DURATION', DEFAULT_RECOVERY_DURATION_S,
    guard.durationMinS, guard.durationMaxS,
  );
  const transitionDurationS = readDuration(
    'STRESS_TRANSITION_DURATION', DEFAULT_TRANSITION_DURATION_S,
    guard.transitionDurationMinS, guard.transitionDurationMaxS,
  );
  const gracefulStopS = readDuration(
    'STRESS_GRACEFUL_STOP', DEFAULT_GRACEFUL_STOP_S,
    guard.gracefulStopMinS, guard.gracefulStopMaxS,
  );
  const stageGapS = readNonNegativeDuration(
    'STRESS_STAGE_GAP', DEFAULT_STAGE_GAP_S,
    guard.stageGapMinS, guard.stageGapMaxS,
  );
  // This is what limits any tail overlap to at most two adjacent scenarios.
  if (stressDurationS < gracefulStopS ||
      recoveryDurationS < gracefulStopS ||
      transitionDurationS < gracefulStopS) {
    throw new Error(
      `STRESS_DURATION, STRESS_RECOVERY_DURATION and ` +
      `STRESS_TRANSITION_DURATION must each be >= STRESS_GRACEFUL_STOP ` +
      `(${gracefulStopS}s) so a stage tail cannot span two later scenarios`,
    );
  }
  const preVus = readInteger('PRE_VUS', DEFAULT_PRE_VUS, guard.preVusMin, guard.maxVusMax);
  const maxVus = readInteger('MAX_VUS', DEFAULT_MAX_VUS, guard.preVusMin, guard.maxVusMax);
  if (preVus > maxVus) {
    throw new Error(
      `VUs must satisfy ${guard.preVusMin} <= PRE_VUS <= MAX_VUS <= ${guard.maxVusMax}`,
    );
  }
  const recoveryRate = readInteger(
    'STRESS_RECOVERY_RATE', DEFAULT_RECOVERY_RATE,
    guard.rateMin, guard.rateMax,
  );

  const basePrefix = __ENV.STRESS_ORDER_PREFIX || '';
  const summaryPath = __ENV.STRESS_SUMMARY_PATH || 'payment-create-stress-summary.json';
  const stages = [];
  const stageBuilders = [];
  let cursorS = 0;

  function addStage(stage) {
    stage.startTimeS = cursorS;
    stage.orderPrefix = basePrefix + stage.orderToken;
    stage.metricPrefix = `stress_${stage.key}`;
    stages.push(stage);
    stageBuilders.push(stage.orderToken);
    cursorS += stage.durationS + stageGapS;
  }

  for (let index = 0; index < ratesInfo.rates.length; index += 1) {
    const rate = ratesInfo.rates[index];
    addStage(makeSteadyStage(
      `stress${rate}`, `s${rate}`, 'stress', rate, stressDurationS, `S${rate}`,
    ));
    if (index + 1 < ratesInfo.rates.length) {
      const nextRate = ratesInfo.rates[index + 1];
      addStage(makeTransitionStage(rate, nextRate, transitionDurationS));
    }
  }
  const lastStressRate = ratesInfo.rates[ratesInfo.rates.length - 1];
  if (lastStressRate !== recoveryRate) {
    addStage(makeTransitionStage(lastStressRate, recoveryRate, transitionDurationS));
  }
  addStage(makeSteadyStage(
    `recovery${recoveryRate}`, `r${recoveryRate}`, 'recovery', recoveryRate,
    recoveryDurationS, `R${recoveryRate}`,
  ));

  const stagesByName = {};
  const steadyStageNames = [];
  const transitionStageNames = [];
  const recoveryStageNames = [];
  let totalPlannedIterations = 0;
  let plannedEndS = 0;
  let maxOrderTokenLength = 0;
  for (let index = 0; index < stages.length; index += 1) {
    const stage = stages[index];
    if (stagesByName[stage.name]) {
      throw new Error(`duplicate stress stage name ${stage.name}`);
    }
    stagesByName[stage.name] = stage;
    if (stage.kind === 'steady') {
      steadyStageNames.push(stage.name);
    } else {
      transitionStageNames.push(stage.name);
    }
    if (stage.phase === 'recovery') {
      recoveryStageNames.push(stage.name);
    }
    totalPlannedIterations += stage.plannedIterations;
    plannedEndS = Math.max(plannedEndS, stage.startTimeS + stage.durationS);
    if (stage.orderToken.length > maxOrderTokenLength) {
      maxOrderTokenLength = stage.orderToken.length;
    }
  }

  return {
    profile: 'stress-ladder',
    mode: 'independent-stress-ladder',
    flow: 'create-payment',
    trial: false,
    formalBenchmark: false,
    explicitStress: true,
    baseUrl: __ENV.BASE_URL || '',
    apiKey: __ENV.PERF_API_KEY || '',
    basePrefix,
    summaryPath,
    rates: ratesInfo.rates.slice(),
    ratesOverridden: ratesInfo.overridden,
    recoveryRate,
    stressDurationS,
    recoveryDurationS,
    transitionDurationS,
    gracefulStopS,
    stageGapS,
    continuousLadder: stageGapS === 0,
    preVus,
    maxVus,
    stages,
    stagesByName,
    steadyStageNames,
    transitionStageNames,
    recoveryStageNames,
    totalPlannedIterations,
    plannedEndS,
    maxOrderTokenLength,
    startLagToleranceMs: guard.startLagToleranceMs,
    endOverrunToleranceMs: guard.endOverrunToleranceMs,
    overlapToleranceMs: guard.overlapToleranceMs,
  };
}

function requireStressPrefix(value, envName) {
  if (!value) {
    throw new Error(
      `${envName} is required; use a unique STR-prefixed stress prefix that is ` +
      'independent from formal run ORDER_PREFIX values',
    );
  }
  requireOrderPrefix(value, envName);
  if (value.indexOf('STR') !== 0) {
    throw new Error(`${envName} must start with STR`);
  }
  return value;
}

export function assertStressRuntime(config) {
  if (__ENV.STRESS !== '1') {
    throw new Error(
      'STRESS=1 is required: stress.js only executes an explicit stress ladder ' +
      'and must not be started by accident',
    );
  }
  if (!config.baseUrl) {
    throw new Error(
      'BASE_URL is required and must be a fixed loopback ' +
      'http://127.0.0.1:<port> URL (never a shared or remote service)',
    );
  }
  requireLoopbackBaseUrl(config.baseUrl);
  requireApiKey(config.apiKey);
  requireStressPrefix(config.basePrefix, 'STRESS_ORDER_PREFIX');
  if (config.basePrefix.length + config.maxOrderTokenLength > 40) {
    throw new Error(
      'STRESS_ORDER_PREFIX plus the longest per-stage token ' +
      `(${config.maxOrderTokenLength} chars) must be at most 40 alphanumeric characters`,
    );
  }
  if (!config.summaryPath) {
    throw new Error('STRESS_SUMMARY_PATH must not be empty');
  }
  const seen = {};
  for (let index = 0; index < config.stages.length; index += 1) {
    const stage = config.stages[index];
    requireOrderPrefix(stage.orderPrefix, `${stage.name} order prefix`);
    if (seen[stage.orderPrefix]) {
      throw new Error(`duplicate per-stage order prefix ${stage.orderPrefix}`);
    }
    seen[stage.orderPrefix] = true;
  }
  return config;
}

export function describeStressConfig(config) {
  const stages = [];
  for (let index = 0; index < config.stages.length; index += 1) {
    const stage = config.stages[index];
    stages.push(
      `${stage.name}:${stage.kind}:${stage.fromRate}->${stage.toRate}/s` +
      `@${stage.startTimeS}s+${stage.durationS}s:${stage.orderPrefix}`,
    );
  }
  return [
    'independent=true',
    'formal_benchmark=false',
    'explicit_stress=true',
    `mode=${config.mode}`,
    `profile=${config.profile}`,
    `flow=${config.flow}`,
    `base=${config.baseUrl}`,
    `rates=${config.rates.join(',')}`,
    `recovery_rate=${config.recoveryRate}`,
    `duration=${config.stressDurationS}s`,
    `recovery_duration=${config.recoveryDurationS}s`,
    `transition_duration=${config.transitionDurationS}s`,
    `gap=${config.stageGapS}s`,
    `graceful_stop=${config.gracefulStopS}s`,
    `preVus=${config.preVus}`,
    `maxVus=${config.maxVus}`,
    `prefix=${config.basePrefix}`,
    `summary=${config.summaryPath}`,
    `stages=${stages.join('|')}`,
  ].join(' ');
}

function metricName(prefix, suffix) {
  return `${prefix}_${suffix}`;
}

function droppedMetricName(stageName) {
  return `dropped_iterations{scenario:${stageName}}`;
}

// Create one independent metric family per stage. A global metric tag would
// only be aggregated together in k6's summary, so per-stage metric names are
// what make P95/P99, error, and drop evidence inspectable in handleSummary.
export function createStressStageMetrics(config) {
  const byScenario = {};
  for (let index = 0; index < config.stages.length; index += 1) {
    const stage = config.stages[index];
    const prefix = stage.metricPrefix;
    byScenario[stage.name] = {
      iterationsStarted: new Counter(metricName(prefix, 'iterations_started')),
      iterationsCompleted: new Counter(metricName(prefix, 'iterations_completed')),
      httpRequests: new Counter(metricName(prefix, 'http_requests')),
      httpDurationSamples: new Counter(metricName(prefix, 'http_duration_samples')),
      httpDuration: new Trend(metricName(prefix, 'http_duration_ms')),
      businessOK: new Rate(metricName(prefix, 'business_ok')),
      responseReceived: new Rate(metricName(prefix, 'response_received')),
      httpFailed: new Rate(metricName(prefix, 'http_failed')),
      businessFail: new Counter(metricName(prefix, 'business_fail')),
      issues: new Counter(metricName(prefix, 'issues')),
      timeout: new Counter(metricName(prefix, 'timeout')),
      transportError: new Counter(metricName(prefix, 'transport_error')),
      status5xx: new Counter(metricName(prefix, 'status_5xx')),
      status4xx: new Counter(metricName(prefix, 'status_4xx')),
      statusOther: new Counter(metricName(prefix, 'status_other')),
      scenarioStart: new Trend(metricName(prefix, 'scenario_start_epoch_ms')),
      iterationStart: new Trend(metricName(prefix, 'iteration_start_epoch_ms')),
      iterationEnd: new Trend(metricName(prefix, 'iteration_end_epoch_ms')),
    };
  }
  return byScenario;
}

// Thresholds are global correctness gates from the shared flow, per-stage
// target/error gates, and a real per-scenario k6 drop gate. Naming
// dropped_iterations{scenario:NAME} here is what makes k6 materialize that
// submetric in handleSummary. Per-stage count thresholds also force missing
// stage metrics to appear as explicit zero/false values rather than vanishing.
export function createStressThresholds(config) {
  const thresholds = Object.assign({}, strictCreatePaymentThresholds());
  for (let index = 0; index < config.stages.length; index += 1) {
    const stage = config.stages[index];
    const prefix = stage.metricPrefix;
    const lower = stage.targetLower;
    const upper = stage.targetUpper;
    thresholds[metricName(prefix, 'iterations_started')] = [
      `count>=${lower}`,
      `count<=${upper}`,
    ];
    thresholds[metricName(prefix, 'iterations_completed')] = [
      `count>=${lower}`,
      `count<=${upper}`,
    ];
    thresholds[metricName(prefix, 'http_requests')] = [
      `count>=${lower}`,
      `count<=${upper}`,
    ];
    thresholds[metricName(prefix, 'http_duration_samples')] = [
      `count>=${lower}`,
      `count<=${upper}`,
    ];
    thresholds[metricName(prefix, 'business_ok')] = ['rate==1'];
    thresholds[metricName(prefix, 'response_received')] = ['rate==1'];
    thresholds[metricName(prefix, 'http_failed')] = ['rate==0'];
    thresholds[metricName(prefix, 'business_fail')] = ['count==0'];
    thresholds[metricName(prefix, 'issues')] = ['count==0'];
    thresholds[metricName(prefix, 'timeout')] = ['count==0'];
    thresholds[metricName(prefix, 'transport_error')] = ['count==0'];
    thresholds[metricName(prefix, 'status_5xx')] = ['count==0'];
    thresholds[metricName(prefix, 'status_4xx')] = ['count==0'];
    thresholds[metricName(prefix, 'status_other')] = ['count==0'];
    thresholds[droppedMetricName(stage.name)] = ['count==0'];
  }
  return thresholds;
}

export function beginStressIteration(metrics) {
  metrics.iterationsStarted.add(1);
  metrics.scenarioStart.add(exec.scenario.startTime);
  metrics.iterationStart.add(Date.now());
}

export function finishStressIteration(metrics, endEpochMs) {
  metrics.iterationEnd.add(endEpochMs);
}

export function recordStressOutcome(metrics, outcome) {
  metrics.httpRequests.add(1);
  if (outcome.duration_ms !== null && outcome.duration_ms !== undefined) {
    metrics.httpDuration.add(outcome.duration_ms);
    metrics.httpDurationSamples.add(1);
  }
  metrics.responseReceived.add(outcome.response_received ? 1 : 0);
  metrics.httpFailed.add(
    outcome.status === 0 || outcome.status >= 400 ? 1 : 0,
  );
  if (outcome.response_received) {
    metrics.businessOK.add(outcome.business_ok ? 1 : 0);
    if (!outcome.business_ok) {
      metrics.businessFail.add(1);
    }
  }
  if (outcome.has_issues) {
    metrics.issues.add(1);
  }
  if (outcome.timeout) {
    metrics.timeout.add(1);
  }
  if (outcome.transport_error) {
    metrics.transportError.add(1);
  }
  if (outcome.status_5xx) {
    metrics.status5xx.add(1);
  }
  if (outcome.status_4xx) {
    metrics.status4xx.add(1);
  }
  if (outcome.status_other) {
    metrics.statusOther.add(1);
  }
}

function metric(data, name) {
  const metrics = data && data.metrics;
  if (!metrics || typeof metrics !== 'object') {
    return null;
  }
  const value = metrics[name];
  return value && typeof value === 'object' ? value : null;
}

function values(data, name) {
  const entry = metric(data, name);
  return entry && entry.values && typeof entry.values === 'object'
    ? entry.values
    : {};
}

function finiteNumber(value) {
  return typeof value === 'number' && Number.isFinite(value) ? value : null;
}

function nonNegativeInteger(value) {
  if (typeof value !== 'number' || !Number.isFinite(value)) {
    return null;
  }
  if (value < 0 || Math.floor(value) !== value) {
    return null;
  }
  return value;
}

function readCounter(data, name) {
  return nonNegativeInteger(values(data, name).count);
}

function readRate(data, name) {
  const raw = values(data, name);
  const rate = finiteNumber(raw.rate);
  const passes = nonNegativeInteger(raw.passes);
  const fails = nonNegativeInteger(raw.fails);
  const samples = passes === null || fails === null ? null : passes + fails;
  return { rate, passes, fails, samples };
}

function readTrend(data, name) {
  const raw = values(data, name);
  return {
    min: finiteNumber(raw.min),
    max: finiteNumber(raw.max),
    p95: finiteNumber(raw['p(95)']),
    p99: finiteNumber(raw['p(99)']),
  };
}

function utcFromEpochMs(value) {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return null;
  }
  return new Date(value).toISOString();
}

function thresholdFailures(data) {
  const metrics = data && data.metrics;
  if (!metrics || typeof metrics !== 'object') {
    return ['k6 summary has no metrics object'];
  }
  const failures = [];
  const names = Object.keys(metrics).sort();
  for (let index = 0; index < names.length; index += 1) {
    const name = names[index];
    const entry = metrics[name];
    const thresholds = entry && entry.thresholds;
    if (!thresholds || typeof thresholds !== 'object') {
      continue;
    }
    const expressions = Object.keys(thresholds).sort();
    for (let t = 0; t < expressions.length; t += 1) {
      const expression = expressions[t];
      const result = thresholds[expression];
      if (!result || result.ok !== true) {
        failures.push(`${name}: ${expression}`);
      }
    }
  }
  return failures;
}

function stageWindow(stage, data, setupData, config, stats) {
  let plannedStartMs = stats.scenarioStart.min;
  let plannedStartSource = 'scenario_start_metric';
  if (plannedStartMs === null) {
    const setupStart = setupData
      ? finiteNumber(setupData.run_started_epoch_ms)
      : null;
    if (setupStart !== null) {
      plannedStartMs = setupStart + stage.startTimeS * 1000;
      plannedStartSource = 'setup_epoch_plus_offset';
    } else {
      plannedStartSource = 'unavailable';
    }
  }
  const plannedEndMs = plannedStartMs === null
    ? null
    : plannedStartMs + stage.durationS * 1000;
  const observedStartMs = stats.iterationStart.min;
  const observedEndMs = stats.iterationEnd.max;
  const startLagMs = plannedStartMs === null || observedStartMs === null
    ? null
    : Math.round(observedStartMs - plannedStartMs);
  const overrunMs = plannedEndMs === null || observedEndMs === null
    ? null
    : Math.round(observedEndMs - plannedEndMs);
  const spanMs = observedStartMs === null || observedEndMs === null
    ? null
    : Math.round(observedEndMs - observedStartMs);

  const issues = [];
  if (plannedStartMs === null) {
    issues.push('planned_start_missing');
  }
  if (observedStartMs === null) {
    issues.push('observed_first_start_missing');
  }
  if (observedEndMs === null) {
    issues.push('observed_last_end_missing');
  }
  if (startLagMs !== null && startLagMs > config.startLagToleranceMs) {
    issues.push('stage_started_late');
  }
  if (startLagMs !== null && startLagMs < -config.startLagToleranceMs) {
    issues.push('stage_started_early');
  }
  if (overrunMs !== null &&
      overrunMs > config.gracefulStopS * 1000 + config.endOverrunToleranceMs) {
    issues.push('stage_overran_graceful_stop');
  }
  if (spanMs !== null && spanMs < 0) {
    issues.push('observed_window_inverted');
  }

  return {
    planned_start_epoch_ms: plannedStartMs,
    planned_end_epoch_ms: plannedEndMs,
    planned_start_source: plannedStartSource,
    planned_start_utc: utcFromEpochMs(plannedStartMs),
    planned_end_utc: utcFromEpochMs(plannedEndMs),
    scenario_start_utc: utcFromEpochMs(stats.scenarioStart.min),
    observed_first_start_epoch_ms: observedStartMs,
    observed_last_end_epoch_ms: observedEndMs,
    observed_first_start_utc: utcFromEpochMs(observedStartMs),
    observed_last_end_utc: utcFromEpochMs(observedEndMs),
    observed_span_ms: spanMs,
    start_lag_ms: startLagMs,
    overrun_ms: overrunMs,
    overlap_with_previous: false,
    unexpected_overlap: false,
    overlap_pairs: [],
    timing_issues: issues,
    timing_clean: issues.length === 0,
    policy: (
      'samples belong to the scenario that started them; a transition starts ' +
      'at the previous scenario duration boundary; adjacent tails may overlap ' +
      'for at most gracefulStop'
    ),
  };
}

function stageSummary(stage, data, setupData, config) {
  const prefix = stage.metricPrefix;
  const planned = stage.plannedIterations;
  const started = readCounter(data, metricName(prefix, 'iterations_started'));
  const completed = readCounter(data, metricName(prefix, 'iterations_completed'));
  const httpRequests = readCounter(data, metricName(prefix, 'http_requests'));
  const httpDurationSamples = readCounter(
    data, metricName(prefix, 'http_duration_samples'),
  );
  const httpDuration = readTrend(data, metricName(prefix, 'http_duration_ms'));
  const businessOK = readRate(data, metricName(prefix, 'business_ok'));
  const responseReceived = readRate(data, metricName(prefix, 'response_received'));
  const httpFailed = readRate(data, metricName(prefix, 'http_failed'));
  const businessFail = readCounter(data, metricName(prefix, 'business_fail'));
  const issues = readCounter(data, metricName(prefix, 'issues'));
  const timeout = readCounter(data, metricName(prefix, 'timeout'));
  const transportError = readCounter(data, metricName(prefix, 'transport_error'));
  const status5xx = readCounter(data, metricName(prefix, 'status_5xx'));
  const status4xx = readCounter(data, metricName(prefix, 'status_4xx'));
  const statusOther = readCounter(data, metricName(prefix, 'status_other'));
  const sceneStart = readTrend(
    data, metricName(prefix, 'scenario_start_epoch_ms'),
  );
  const iterationStart = readTrend(
    data, metricName(prefix, 'iteration_start_epoch_ms'),
  );
  const iterationEnd = readTrend(
    data, metricName(prefix, 'iteration_end_epoch_ms'),
  );
  const droppedMetric = droppedMetricName(stage.name);
  const droppedPresent = metric(data, droppedMetric) !== null;
  const dropped = readCounter(data, droppedMetric);

  const missing = [];
  const counters = [
    ['iterations_started', started],
    ['iterations_completed', completed],
    ['http_requests', httpRequests],
    ['http_duration_samples', httpDurationSamples],
    ['business_fail', businessFail],
    ['issues', issues],
    ['timeout', timeout],
    ['transport_error', transportError],
    ['status_5xx', status5xx],
    ['status_4xx', status4xx],
    ['status_other', statusOther],
  ];
  for (let index = 0; index < counters.length; index += 1) {
    if (counters[index][1] === null) {
      missing.push(`${prefix}_${counters[index][0]}.count`);
    }
  }
  if (responseReceived.rate === null || responseReceived.samples === null ||
      responseReceived.samples === 0) {
    missing.push(`${prefix}_response_received.rate`);
  }
  if (httpFailed.rate === null || httpFailed.samples === null ||
      httpFailed.samples === 0) {
    missing.push(`${prefix}_http_failed.rate`);
  }
  if (businessOK.rate === null || businessOK.samples === null ||
      businessOK.samples === 0) {
    missing.push(`${prefix}_business_ok.rate`);
  }
  if (httpDuration.p95 === null) {
    missing.push(`${prefix}_http_duration_ms.p(95)`);
  }
  if (httpDuration.p99 === null) {
    missing.push(`${prefix}_http_duration_ms.p(99)`);
  }
  if (dropped === null || !droppedPresent) {
    missing.push(`${droppedMetric}.count`);
  }

  const window = stageWindow(stage, data, setupData, config, {
    scenarioStart: sceneStart,
    iterationStart,
    iterationEnd,
  });
  if (window.planned_start_epoch_ms === null) {
    missing.push(`${stage.name}.window.planned_start`);
  }
  if (window.observed_first_start_epoch_ms === null) {
    missing.push(`${stage.name}.window.observed_first_start`);
  }
  if (window.observed_last_end_epoch_ms === null) {
    missing.push(`${stage.name}.window.observed_last_end`);
  }

  const failures = [];
  const startedTargetMet = started !== null &&
    started >= stage.targetLower && started <= stage.targetUpper;
  const completedTargetMet = completed !== null &&
    completed >= stage.targetLower && completed <= stage.targetUpper;
  if (started !== null && !startedTargetMet) {
    failures.push(
      `started_iterations ${started} outside ${stage.targetLower}..` +
      `${stage.targetUpper} (${stage.targetCheck})`,
    );
  }
  if (completed !== null && !completedTargetMet) {
    failures.push(
      `completed_iterations ${completed} outside ${stage.targetLower}..` +
      `${stage.targetUpper} (${stage.targetCheck})`,
    );
  }
  const accountedStarted = started === null || dropped === null
    ? null
    : started + dropped;
  const accountedCompleted = completed === null || dropped === null
    ? null
    : completed + dropped;
  const dropAccountingOk = accountedStarted !== null &&
    accountedStarted >= stage.targetLower && accountedStarted <= stage.targetUpper &&
    accountedCompleted !== null &&
    accountedCompleted >= stage.targetLower && accountedCompleted <= stage.targetUpper;
  if (dropped !== null && dropped !== 0) {
    failures.push(`k6 per-scenario dropped_iterations ${dropped} != 0`);
  }
  if (accountedStarted !== null && !dropAccountingOk) {
    failures.push(
      `started+dropped ${accountedStarted} / completed+dropped ` +
      `${accountedCompleted} outside ${stage.targetLower}..${stage.targetUpper}`,
    );
  }
  if (started !== null && httpRequests !== null && started !== httpRequests) {
    failures.push(
      `http_requests ${httpRequests} != started_iterations ${started}`,
    );
  }
  if (completed !== null && httpRequests !== null && completed !== httpRequests) {
    failures.push(
      `completed_iterations ${completed} != http_requests ${httpRequests}`,
    );
  }
  if (httpRequests !== null && httpDurationSamples !== null &&
      httpDurationSamples !== httpRequests) {
    failures.push(
      `http_duration_samples ${httpDurationSamples} != http_requests ${httpRequests}`,
    );
  }
  if (responseReceived.samples !== null && httpRequests !== null &&
      responseReceived.samples !== httpRequests) {
    failures.push(
      `response_received.samples ${responseReceived.samples} != http_requests ${httpRequests}`,
    );
  }
  if (responseReceived.rate !== null && responseReceived.rate !== 1) {
    failures.push(`response_received.rate ${responseReceived.rate} != 1`);
  }
  if (businessOK.samples !== null && responseReceived.passes !== null &&
      businessOK.samples !== responseReceived.passes) {
    failures.push(
      `business_ok.samples ${businessOK.samples} != ` +
      `response_received.passes ${responseReceived.passes}`,
    );
  }
  if (businessOK.rate !== null && businessOK.rate !== 1) {
    failures.push(`business_ok.rate ${businessOK.rate} != 1`);
  }
  if (httpFailed.rate !== null && httpFailed.rate !== 0) {
    failures.push(`http_failed.rate ${httpFailed.rate} != 0`);
  }
  const zeroCounters = [
    ['business_fail', businessFail],
    ['issues', issues],
    ['timeout', timeout],
    ['transport_error', transportError],
    ['status_5xx', status5xx],
    ['status_4xx', status4xx],
    ['status_other', statusOther],
  ];
  for (let index = 0; index < zeroCounters.length; index += 1) {
    if (zeroCounters[index][1] !== null && zeroCounters[index][1] !== 0) {
      failures.push(`${zeroCounters[index][0]} ${zeroCounters[index][1]} != 0`);
    }
  }
  if (!window.timing_clean) {
    failures.push(`window timing unclean: ${window.timing_issues.join(',')}`);
  }

  let stageStatus = 'ok';
  const hardError = (
    (businessFail !== null && businessFail > 0) ||
    (issues !== null && issues > 0) ||
    (timeout !== null && timeout > 0) ||
    (transportError !== null && transportError > 0) ||
    (status5xx !== null && status5xx > 0) ||
    (status4xx !== null && status4xx > 0) ||
    (statusOther !== null && statusOther > 0) ||
    (responseReceived.samples !== null && responseReceived.samples > 0 &&
      responseReceived.rate !== 1) ||
    (httpFailed.samples !== null && httpFailed.samples > 0 &&
      httpFailed.rate !== 0)
  );
  if (hardError) {
    stageStatus = 'failed';
  } else if (missing.length > 0) {
    stageStatus = 'incomplete';
  } else if (failures.length > 0) {
    stageStatus = 'failed';
  }

  return {
    scenario: stage.name,
    kind: stage.kind,
    phase: stage.phase,
    direction: stage.direction,
    from_rps: stage.fromRate,
    to_rps: stage.toRate,
    target_rps: stage.rate,
    planned_rps: stage.kind === 'ramp'
      ? (stage.fromRate + stage.toRate) / 2
      : stage.rate,
    duration_s: stage.durationS,
    start_offset_s: stage.startTimeS,
    planned_iterations: planned,
    planned_iterations_semantics: stage.kind === 'ramp'
      ? 'round(average(from,to) * duration)'
      : 'rate * duration',
    target_check: stage.targetCheck,
    target_lower: stage.targetLower,
    target_upper: stage.targetUpper,
    target_tolerance: stage.targetTolerance,
    order_prefix: stage.orderPrefix,
    actual: {
      started_iterations: started,
      completed_iterations: completed,
      http_requests: httpRequests,
      started_rps: started === null || stage.durationS === 0
        ? null
        : Math.round((started / stage.durationS) * 1000000) / 1000000,
      completed_rps: completed === null || stage.durationS === 0
        ? null
        : Math.round((completed / stage.durationS) * 1000000) / 1000000,
      http_rps: httpRequests === null || stage.durationS === 0
        ? null
        : Math.round((httpRequests / stage.durationS) * 1000000) / 1000000,
      started_minus_planned: started === null ? null : started - planned,
    },
    http: {
      sample_role: stage.kind === 'ramp' ? 'transition_only' : 'steady_stage',
      included_in_steady_percentiles: stage.kind !== 'ramp',
      requests: httpRequests,
      responses: responseReceived.passes,
      duration_samples: httpDurationSamples,
      p95_ms: httpDuration.p95,
      p99_ms: httpDuration.p99,
      failed_rate: httpFailed.rate,
      failed_samples: httpFailed.samples,
    },
    business: {
      ok_rate: businessOK.rate,
      ok_samples: businessOK.samples,
      response_received_rate: responseReceived.rate,
      response_received_samples: responseReceived.samples,
      business_fail: businessFail,
      issues: issues,
      timeout: timeout,
      transport_error: transportError,
      status_5xx: status5xx,
      status_4xx: status4xx,
      status_other: statusOther,
    },
    scheduling: {
      planned_iterations: planned,
      started_iterations: started,
      completed_iterations: completed,
      k6_dropped_iterations: dropped,
      k6_dropped_iterations_present: droppedPresent,
      k6_dropped_iterations_scope: 'scenario',
      k6_dropped_iterations_submetric: droppedMetric,
      unstarted_arrival_slots: started === null
        ? null
        : Math.max(0, planned - started),
      surplus_arrival_slots: started === null
        ? null
        : Math.max(0, started - planned),
      accounted_started_iterations: accountedStarted,
      accounted_completed_iterations: accountedCompleted,
      started_target_met: started === null ? null : startedTargetMet,
      completed_target_met: completed === null ? null : completedTargetMet,
      drop_accounting_ok: dropAccountingOk,
      drop_accounting_target_lower: stage.targetLower,
      drop_accounting_target_upper: stage.targetUpper,
      note: (
        'k6_dropped_iterations is the real per-scenario k6 counter; ' +
        'unstarted_arrival_slots (planned-started) is separate evidence and is ' +
        'not used as the drop count'
      ),
    },
    window: window,
    missing: missing,
    stage_ok: stageStatus === 'ok',
    stage_status: stageStatus,
    failure_reasons: failures,
  };
}

function markStageFailed(stage, reason) {
  stage.stage_ok = false;
  if (stage.stage_status === 'ok') {
    stage.stage_status = 'failed';
  }
  if (stage.failure_reasons.indexOf(reason) === -1) {
    stage.failure_reasons.push(reason);
  }
}

function maxConcurrentWindows(stages) {
  const events = [];
  for (let index = 0; index < stages.length; index += 1) {
    const window = stages[index].window;
    if (window.observed_first_start_epoch_ms === null ||
        window.observed_last_end_epoch_ms === null) {
      continue;
    }
    events.push({ time: window.observed_first_start_epoch_ms, delta: 1 });
    events.push({ time: window.observed_last_end_epoch_ms, delta: -1 });
  }
  events.sort((left, right) => {
    if (left.time !== right.time) {
      return left.time - right.time;
    }
    return left.delta - right.delta;
  });
  let active = 0;
  let peak = 0;
  for (let index = 0; index < events.length; index += 1) {
    active += events[index].delta;
    if (active > peak) {
      peak = active;
    }
  }
  return peak;
}

// Only a short tail between adjacent scenarios is acceptable. Non-adjacent
// overlap or more than two simultaneous observed windows is a hard failure.
function markOverlaps(stages, config) {
  const pairs = [];
  const unexpected = [];
  for (let index = 0; index < stages.length; index += 1) {
    const current = stages[index];
    for (let previousIndex = 0; previousIndex < index; previousIndex += 1) {
      const previous = stages[previousIndex];
      const previousEnd = previous.window.observed_last_end_epoch_ms;
      const currentStart = current.window.observed_first_start_epoch_ms;
      if (previousEnd === null || currentStart === null) {
        continue;
      }
      if (currentStart >= previousEnd) {
        continue;
      }
      const overlapMs = Math.round(previousEnd - currentStart);
      const adjacent = index === previousIndex + 1;
      const allowed = adjacent &&
        overlapMs <= config.gracefulStopS * 1000 + config.overlapToleranceMs;
      pairs.push({
        previous: previous.scenario,
        current: current.scenario,
        overlap_ms: overlapMs,
        adjacent: adjacent,
        allowed: allowed,
      });
      current.window.overlap_pairs.push({
        previous: previous.scenario,
        overlap_ms: overlapMs,
        adjacent: adjacent,
        allowed: allowed,
      });
      if (adjacent) {
        current.window.overlap_with_previous = true;
      }
      if (!allowed) {
        current.window.unexpected_overlap = true;
        const reason = adjacent
          ? `overlap with ${previous.scenario} exceeds gracefulStop`
          : `non-adjacent overlap with ${previous.scenario}`;
        markStageFailed(current, reason);
        unexpected.push({
          previous: previous.scenario,
          current: current.scenario,
          overlap_ms: overlapMs,
          adjacent: adjacent,
          reason: reason,
        });
      }
    }
  }
  const peak = maxConcurrentWindows(stages);
  if (peak > 2) {
    for (let index = 0; index < stages.length; index += 1) {
      if (stages[index].window.observed_first_start_epoch_ms !== null) {
        markStageFailed(stages[index], 'more than two scenarios overlapped');
      }
    }
    unexpected.push({
      previous: null,
      current: null,
      overlap_ms: null,
      adjacent: false,
      reason: 'more than two scenarios overlapped',
      max_concurrent_scenarios: peak,
    });
  }
  return { pairs, unexpected, peak };
}

function crossCheck(globalValue, stageSum, label) {
  return {
    label: label,
    global: globalValue,
    stage_sum: stageSum,
    match: globalValue !== null && stageSum !== null && globalValue === stageSum,
  };
}

function sumStageField(stages, getter) {
  let total = 0;
  for (let index = 0; index < stages.length; index += 1) {
    const value = getter(stages[index]);
    if (value === null || value === undefined) {
      return null;
    }
    total += value;
  }
  return total;
}

export function buildStressSummary(data, config) {
  const setupData = data && data.setup_data ? data.setup_data : {};
  const stages = [];
  const stagesByName = {};
  for (let index = 0; index < config.stages.length; index += 1) {
    const stage = stageSummary(config.stages[index], data, setupData, config);
    stages.push(stage);
    stagesByName[stage.scenario] = stage;
  }
  const overlap = markOverlaps(stages, config);

  const globalHttpReqs = readCounter(data, 'http_reqs');
  const globalIterations = readCounter(data, 'iterations');
  const globalStarted = readCounter(data, 'payment_iteration_started');
  const globalBusinessFail = readCounter(data, 'payment_business_fail');
  const globalIssues = readCounter(data, 'payment_issues');
  const globalTimeout = readCounter(data, 'payment_timeout');
  const globalTransport = readCounter(data, 'payment_transport_error');
  const globalStatus5xx = readCounter(data, 'payment_status_5xx');
  const globalStatus4xx = readCounter(data, 'payment_status_4xx');
  const globalStatusOther = readCounter(data, 'payment_status_other');
  const droppedGlobalPresent = metric(data, 'dropped_iterations') !== null;
  const droppedGlobal = readCounter(data, 'dropped_iterations');

  const startedSum = sumStageField(stages, (stage) => stage.actual.started_iterations);
  const completedSum = sumStageField(stages, (stage) => stage.actual.completed_iterations);
  const httpRequestsSum = sumStageField(stages, (stage) => stage.actual.http_requests);
  const droppedSum = sumStageField(
    stages, (stage) => stage.scheduling.k6_dropped_iterations,
  );
  const stageErrorSums = {
    payment_business_fail: sumStageField(
      stages, (stage) => stage.business.business_fail,
    ),
    payment_issues: sumStageField(stages, (stage) => stage.business.issues),
    payment_timeout: sumStageField(stages, (stage) => stage.business.timeout),
    payment_transport_error: sumStageField(
      stages, (stage) => stage.business.transport_error,
    ),
    payment_status_5xx: sumStageField(stages, (stage) => stage.business.status_5xx),
    payment_status_4xx: sumStageField(stages, (stage) => stage.business.status_4xx),
    payment_status_other: sumStageField(
      stages, (stage) => stage.business.status_other,
    ),
  };

  const checks = [
    crossCheck(globalHttpReqs, httpRequestsSum, 'http_reqs vs stage http_requests'),
    crossCheck(globalIterations, completedSum, 'iterations vs stage completed'),
    crossCheck(
      globalStarted, startedSum, 'payment_iteration_started vs stage started',
    ),
    crossCheck(
      droppedGlobal, droppedSum,
      'dropped_iterations vs per-scenario dropped sum',
    ),
    crossCheck(
      globalBusinessFail, stageErrorSums.payment_business_fail,
      'payment_business_fail vs stage sum',
    ),
    crossCheck(
      globalIssues, stageErrorSums.payment_issues,
      'payment_issues vs stage sum',
    ),
    crossCheck(
      globalTimeout, stageErrorSums.payment_timeout,
      'payment_timeout vs stage sum',
    ),
    crossCheck(
      globalTransport, stageErrorSums.payment_transport_error,
      'payment_transport_error vs stage sum',
    ),
    crossCheck(
      globalStatus5xx, stageErrorSums.payment_status_5xx,
      'payment_status_5xx vs stage sum',
    ),
    crossCheck(
      globalStatus4xx, stageErrorSums.payment_status_4xx,
      'payment_status_4xx vs stage sum',
    ),
    crossCheck(
      globalStatusOther, stageErrorSums.payment_status_other,
      'payment_status_other vs stage sum',
    ),
  ];
  let crossCheckOk = true;
  for (let index = 0; index < checks.length; index += 1) {
    if (!checks[index].match) {
      crossCheckOk = false;
    }
  }

  const allStagesCorePresent = stages.every((stage) => stage.missing.length === 0);
  const allStagesTargetMet = stages.every((stage) => (
    stage.scheduling.started_target_met === true &&
    stage.scheduling.completed_target_met === true &&
    stage.scheduling.drop_accounting_ok === true
  ));
  const allStagesNoDrops = stages.every(
    (stage) => stage.scheduling.k6_dropped_iterations === 0,
  );
  let droppedState = 'absent';
  let droppedValue = null;
  let droppedAbsentAccepted = false;
  if (droppedGlobal !== null) {
    droppedValue = droppedGlobal;
    droppedState = droppedGlobal === 0 ? 'reported_zero' : 'reported_positive';
  } else if (!droppedGlobalPresent) {
    if (allStagesTargetMet && allStagesNoDrops) {
      droppedValue = 0;
      droppedState = 'absent_accepted_zero_expected';
      droppedAbsentAccepted = true;
    } else {
      droppedState = 'absent_unverified';
    }
  } else {
    droppedState = 'present_malformed';
  }

  const incompleteStages = [];
  const failedStages = [];
  for (let index = 0; index < stages.length; index += 1) {
    const stage = stages[index];
    if (stage.stage_status === 'incomplete') {
      incompleteStages.push(stage.scenario);
    }
    if (stage.stage_status === 'failed') {
      failedStages.push(stage.scenario);
    }
  }

  const failures = [];
  if (!allStagesCorePresent) {
    failures.push('one or more stages have missing or invalid summary fields');
  }
  if (!allStagesTargetMet) {
    failures.push('one or more stages did not match their planned iteration target');
  }
  if (!allStagesNoDrops) {
    failures.push('one or more stages reported k6 per-scenario dropped iterations');
  }
  if (droppedState === 'reported_positive') {
    failures.push(`k6 dropped_iterations is positive (${droppedGlobal})`);
  }
  if (droppedState === 'absent_unverified' || droppedState === 'present_malformed') {
    failures.push(`dropped_iterations state is ${droppedState}`);
  }
  const globalErrorValues = [
    ['payment_business_fail', globalBusinessFail],
    ['payment_issues', globalIssues],
    ['payment_timeout', globalTimeout],
    ['payment_transport_error', globalTransport],
    ['payment_status_5xx', globalStatus5xx],
    ['payment_status_4xx', globalStatus4xx],
    ['payment_status_other', globalStatusOther],
  ];
  for (let index = 0; index < globalErrorValues.length; index += 1) {
    if (globalErrorValues[index][1] === null) {
      failures.push(`${globalErrorValues[index][0]}.count missing`);
    } else if (globalErrorValues[index][1] !== 0) {
      failures.push(`${globalErrorValues[index][0]} positive`);
    }
  }
  const failuresWithThresholds = failures.slice();
  const k6ThresholdFailures = thresholdFailures(data);
  for (let index = 0; index < k6ThresholdFailures.length; index += 1) {
    failuresWithThresholds.push(`threshold failed: ${k6ThresholdFailures[index]}`);
  }
  if (!crossCheckOk) {
    failuresWithThresholds.push('global/stage metric cross-check mismatch');
  }
  if (overlap.unexpected.length > 0) {
    failuresWithThresholds.push('unexpected scenario window overlap');
  }

  const coreGlobalPresent = (
    globalHttpReqs !== null &&
    globalIterations !== null &&
    globalStarted !== null &&
    globalBusinessFail !== null &&
    globalIssues !== null &&
    globalTimeout !== null &&
    globalTransport !== null &&
    globalStatus5xx !== null &&
    globalStatus4xx !== null &&
    globalStatusOther !== null
  );
  const complete = allStagesCorePresent && coreGlobalPresent && crossCheckOk;
  const anyFailedStage = stages.some((stage) => stage.stage_status === 'failed');
  let overallStatus = 'ok';
  if (anyFailedStage) {
    overallStatus = 'failed';
  } else if (!complete) {
    overallStatus = 'incomplete';
  } else if (failedStages.length > 0 || failuresWithThresholds.length > 0) {
    overallStatus = 'failed';
  }

  const steadyStages = stages.filter((stage) => stage.kind === 'steady');
  const transitionStages = stages.filter((stage) => stage.kind === 'ramp');
  const allSteadyStagesOk = steadyStages.length > 0 &&
    steadyStages.every((stage) => stage.stage_ok);
  const allTransitionStagesOk = transitionStages.length === 0 ||
    transitionStages.every((stage) => stage.stage_ok);
  const runStartedMs = finiteNumber(setupData.run_started_epoch_ms);
  const observedFirsts = stages
    .map((stage) => stage.window.observed_first_start_epoch_ms)
    .filter((value) => value !== null);
  const observedEnds = stages
    .map((stage) => stage.window.observed_last_end_epoch_ms)
    .filter((value) => value !== null);
  const observedFirst = observedFirsts.length > 0
    ? Math.min.apply(null, observedFirsts)
    : null;
  const observedEnd = observedEnds.length > 0
    ? Math.max.apply(null, observedEnds)
    : null;
  const lastPlannedEnd = stages.length > 0
    ? stages[stages.length - 1].window.planned_end_epoch_ms
    : null;
  const windowsClean = stages.every((stage) => stage.window.timing_clean) &&
    overlap.unexpected.length === 0;

  const stageDropped = {};
  for (let index = 0; index < stages.length; index += 1) {
    stageDropped[stages[index].scenario] =
      stages[index].scheduling.k6_dropped_iterations;
  }

  return {
    schema_version: 1,
    generator: 'tests/benchmark/k6/stress.js',
    profile: config.profile,
    mode: config.mode,
    independent: true,
    formal_benchmark: false,
    explicit_stress: true,
    trial: config.trial,
    flow: config.flow,
    run_id: config.basePrefix,
    base_url: config.baseUrl,
    summary_path: config.summaryPath,
    stage_count: stages.length,
    stage_names: stages.map((stage) => stage.scenario),
    steady_stage_names: steadyStages.map((stage) => stage.scenario),
    transition_stage_names: transitionStages.map((stage) => stage.scenario),
    recovery_stage_names: config.recoveryStageNames.slice(),
    stage_plan: config.stages.map((stage) => ({
      stage: stage.name,
      kind: stage.kind,
      phase: stage.phase,
      from_rps: stage.fromRate,
      to_rps: stage.toRate,
      planned_rps: stage.kind === 'ramp'
        ? (stage.fromRate + stage.toRate) / 2
        : stage.rate,
      duration_s: stage.durationS,
      start_offset_s: stage.startTimeS,
      order_prefix: stage.orderPrefix,
      planned_iterations: stage.plannedIterations,
      target_lower: stage.targetLower,
      target_upper: stage.targetUpper,
      target_tolerance: stage.targetTolerance,
    })),
    rates: config.rates.slice(),
    rates_overridden: config.ratesOverridden,
    recovery_rate: config.recoveryRate,
    durations: {
      stress_s: config.stressDurationS,
      recovery_s: config.recoveryDurationS,
      transition_s: config.transitionDurationS,
      stage_gap_s: config.stageGapS,
      graceful_stop_s: config.gracefulStopS,
    },
    continuous_ladder: config.continuousLadder,
    stage_gap_note: config.continuousLadder
      ? 'no deliberate stop between stages; steady and transition scenarios are adjacent'
      : 'explicit STRESS_STAGE_GAP adds a deliberate stop between stages',
    vus: {
      pre_allocated_per_scenario: config.preVus,
      max_per_scenario: config.maxVus,
      total_pre_allocated: config.preVus * stages.length,
      hard_max_per_scenario: 128,
    },
    sample_isolation: {
      steady_only_percentiles: true,
      transition_samples_separate: true,
      transition_merged_into_steady: false,
      recovery_separate_stage: true,
      recovery_merged_with_stress: false,
      whole_run_p99_valid: false,
      raw_k6_http_req_duration_is_mixed: true,
      note: (
        'steady stage percentiles exclude every transition and recovery ' +
        'sample; the raw k6 whole-run http_req_duration mixes all scenarios ' +
        'and must not be reported as a single P99'
      ),
    },
    isolation_note: (
      'single k6 process and single BASE_URL; this script never restarts the app ' +
      'or database, so app/database identity must be held constant by orchestration'
    ),
    timing: {
      run_started_utc: utcFromEpochMs(runStartedMs),
      planned_end_utc: utcFromEpochMs(lastPlannedEnd),
      observed_first_start_utc: utcFromEpochMs(observedFirst),
      observed_last_end_utc: utcFromEpochMs(observedEnd),
      stage_gap_s: config.stageGapS,
      graceful_stop_s: config.gracefulStopS,
      start_lag_tolerance_ms: config.startLagToleranceMs,
      end_overrun_tolerance_ms: config.endOverrunToleranceMs,
      overlap_tolerance_ms: config.overlapToleranceMs,
      overlap_detected: overlap.pairs.length > 0,
      overlap_pairs: overlap.pairs,
      allowed_adjacent_tail_overlap: overlap.unexpected.length === 0,
      unexpected_overlaps: overlap.unexpected,
      max_concurrent_scenarios: overlap.peak,
      windows_clean: windowsClean,
      tail_policy: (
        'tail iterations stay in their starting scenario and may use the ' +
        'scenario gracefulStop; only adjacent short tail overlap is allowed, ' +
        'and transition samples remain separate from steady percentiles'
      ),
    },
    stages: stagesByName,
    overall: {
      status: overallStatus,
      complete: complete,
      all_stages_ok: stages.every((stage) => stage.stage_ok) && complete,
      all_steady_stages_ok: allSteadyStagesOk,
      all_transition_stages_ok: allTransitionStagesOk,
      all_stage_targets_met: allStagesTargetMet,
      all_stages_no_drops: allStagesNoDrops,
      failed_stages: failedStages,
      incomplete_stages: incompleteStages,
      planned_total_iterations: config.totalPlannedIterations,
      started_iterations: startedSum,
      completed_iterations: completedSum,
      http_requests: httpRequestsSum,
      started_minus_planned: startedSum === null
        ? null
        : startedSum - config.totalPlannedIterations,
      dropped_iterations: {
        value: droppedValue,
        state: droppedState,
        metric_present: droppedGlobalPresent,
        absent_accepted_zero_expected: droppedAbsentAccepted,
        tolerance: 0,
        scope: 'global_and_scenario',
        per_stage_breakdown_available: true,
        per_stage: stageDropped,
        per_stage_sum: droppedSum,
        global_equals_per_stage_sum: droppedGlobal !== null &&
          droppedSum !== null && droppedGlobal === droppedSum,
        note: (
          'k6 v2.4.0 materializes dropped_iterations{scenario:NAME} when a ' +
          'threshold names it; per_stage values are real k6 counter values, ' +
          'while unstarted_arrival_slots is reported separately'
        ),
      },
      errors: {
        payment_business_fail: globalBusinessFail,
        payment_issues: globalIssues,
        payment_timeout: globalTimeout,
        payment_transport_error: globalTransport,
        payment_status_5xx: globalStatus5xx,
        payment_status_4xx: globalStatus4xx,
        payment_status_other: globalStatusOther,
      },
      stage_error_sums: stageErrorSums,
      cross_check: {
        ok: crossCheckOk,
        checks: checks,
      },
      threshold_failures: k6ThresholdFailures,
      thresholds_ok: k6ThresholdFailures.length === 0,
      failure_reasons: failuresWithThresholds,
      notes: [
        'not a formal benchmark; not a whole-run single P99',
        'transition samples are reported separately and never merged into a steady stage percentile',
        'drops and errors are retained as evidence and force a non-ok result',
      ],
    },
  };
}

export function renderStressText(summary) {
  const lines = [];
  lines.push('Stress ladder (independent, not formal)');
  lines.push(
    `run_id=${summary.run_id} base=${summary.base_url} ` +
    `status=${summary.overall.status} complete=${summary.overall.complete}`,
  );
  lines.push(
    `timing: gap=${summary.timing.stage_gap_s}s ` +
    `graceful_stop=${summary.timing.graceful_stop_s}s ` +
    `overlap=${summary.timing.overlap_detected} ` +
    `max_concurrent=${summary.timing.max_concurrent_scenarios} ` +
    `windows_clean=${summary.timing.windows_clean}`,
  );
  for (let index = 0; index < summary.stage_names.length; index += 1) {
    const name = summary.stage_names[index];
    const stage = summary.stages[name];
    lines.push(
      `${name} kind=${stage.kind} phase=${stage.phase} ` +
      `${stage.from_rps}->${stage.to_rps}/s ` +
      `started=${stage.actual.started_iterations}/${stage.planned_iterations} ` +
      `completed=${stage.actual.completed_iterations} ` +
      `p95=${stage.http.p95_ms} p99=${stage.http.p99_ms} ` +
      `business_fail=${stage.business.business_fail} ` +
      `timeout=${stage.business.timeout} ` +
      `transport=${stage.business.transport_error} ` +
      `dropped=${stage.scheduling.k6_dropped_iterations} ` +
      `unstarted=${stage.scheduling.unstarted_arrival_slots} ` +
      `status=${stage.stage_status}`,
    );
  }
  lines.push(
    `overall: dropped=${summary.overall.dropped_iterations.value} ` +
    `(${summary.overall.dropped_iterations.state}) ` +
    `thresholds_ok=${summary.overall.thresholds_ok} ` +
    `failed_stages=${summary.overall.failed_stages.join(',') || '-'}`,
  );
  lines.push(`summary=${summary.summary_path}`);
  lines.push(`stages_summary=${summary.summary_path}.stages.json`);
  return lines.join('\n') + '\n';
}
