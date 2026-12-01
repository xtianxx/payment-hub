// Shared environment resolution for the independent k6 entries.
//
// This module is deliberately small: it is not a profile framework. The
// formal entry (tests/benchmark/payment_create.js) keeps its own protocol and
// limits; only the independent smoke/short-trial entries use this resolver.
//
// The same RATE/DURATION/PRE_VUS/MAX_VUS interface is used by smoke.js and
// run.js, so a smoke run can be adjusted with the same variables as a trial.
// Defaults live at each entry call site; guardrails live here exactly once.

// Rate/VU caps follow the existing formal limits; the duration cap is the
// only tighter guard so an independent run stays a short trial.
export const INDEPENDENT_GUARDRAILS = Object.freeze({
  rateMin: 1,
  rateMax: 400,
  durationMinS: 1,
  durationMaxS: 30,
  preVusMin: 1,
  maxVusMax: 128,
});

const LOOPBACK_RE = /^http:\/\/127\.0\.0\.1:\d+$/;
const INTEGER_RE = /^[1-9]\d*$/;
const DURATION_RE = /^([1-9]\d*)s?$/;
const ORDER_PREFIX_RE = /^[A-Za-z0-9]{1,40}$/;
const STAGE_RE = /^[A-Za-z0-9_-]{1,32}$/;

export function requireLoopbackBaseUrl(value) {
  if (!LOOPBACK_RE.test(value)) {
    throw new Error('BASE_URL must be a fixed loopback http://127.0.0.1:<port> URL');
  }
  return value;
}

export function requireApiKey(value) {
  if (!value) {
    throw new Error('PERF_API_KEY is required');
  }
  return value;
}

export function requireOrderPrefix(value, envName) {
  const name = envName || 'ORDER_PREFIX';
  if (!ORDER_PREFIX_RE.test(value)) {
    throw new Error(`${name} must be 1..40 alphanumeric characters`);
  }
  return value;
}

export function requireStage(value, envName) {
  const name = envName || 'STAGE';
  if (!STAGE_RE.test(value)) {
    throw new Error(`${name} must be 1..32 [A-Za-z0-9_-]`);
  }
  return value;
}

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

function readDurationSeconds(envName, fallback, min, max) {
  const raw = __ENV[envName];
  if (raw === undefined || raw === '') {
    return fallback;
  }
  const match = DURATION_RE.exec(raw);
  if (!match) {
    throw new Error(`${envName} must be whole seconds such as 5s or 5, in [${min}, ${max}]`);
  }
  const value = Number(match[1]);
  if (value < min || value > max) {
    throw new Error(`${envName} must be in [${min}, ${max}] seconds`);
  }
  return value;
}

// Resolves the configurable, non-secret parts at module load so k6 can build
// the scenario options. Runtime validation (loopback URL, API key, order
// prefix) happens in setup() and therefore does not block `k6 inspect`.
export function resolveIndependentConfig(spec) {
  const guard = INDEPENDENT_GUARDRAILS;
  const rate = readInteger('RATE', spec.defaultRate, guard.rateMin, guard.rateMax);
  const durationS = readDurationSeconds(
    'DURATION', spec.defaultDurationS, guard.durationMinS, guard.durationMaxS,
  );
  const preVus = readInteger('PRE_VUS', spec.defaultPreVus, guard.preVusMin, guard.maxVusMax);
  const maxVus = readInteger('MAX_VUS', spec.defaultMaxVus, guard.preVusMin, guard.maxVusMax);
  if (preVus > maxVus) {
    throw new Error(
      `VUs must satisfy ${guard.preVusMin} <= PRE_VUS <= MAX_VUS <= ${guard.maxVusMax}`,
    );
  }

  return {
    mode: spec.mode,
    flow: spec.flow,
    profile: spec.profile,
    stage: spec.stage,
    trial: spec.trial === true,
    formalBenchmark: false,
    baseUrl: __ENV.BASE_URL || '',
    apiKey: __ENV.PERF_API_KEY || '',
    orderPrefix: __ENV[spec.prefixEnv] || '',
    summaryPath: __ENV[spec.summaryEnv] || spec.defaultSummaryPath,
    prefixEnv: spec.prefixEnv,
    prefixNamespace: spec.prefixNamespace,
    summaryEnv: spec.summaryEnv,
    rate,
    durationS,
    duration: `${durationS}s`,
    preVus,
    maxVus,
  };
}

export function assertIndependentRuntime(config) {
  if (!config.baseUrl) {
    throw new Error(
      'BASE_URL is required and must be a fixed loopback http://127.0.0.1:<port> URL ' +
      '(point it at the isolated mock app, never a shared service)',
    );
  }
  requireLoopbackBaseUrl(config.baseUrl);
  requireApiKey(config.apiKey);
  if (!config.orderPrefix) {
    throw new Error(
      `${config.prefixEnv} is required; use a unique ${config.prefixNamespace} prefix ` +
      'that is independent from the formal run ORDER_PREFIX',
    );
  }
  requireOrderPrefix(config.orderPrefix, config.prefixEnv);
  if (config.orderPrefix.indexOf(config.prefixNamespace) !== 0) {
    throw new Error(
      `${config.prefixEnv} must start with ${config.prefixNamespace} so independent ` +
      'order IDs cannot collide with formal run order IDs',
    );
  }
  if (!config.summaryPath) {
    throw new Error(`${config.summaryEnv} must not be empty`);
  }
  return config;
}

// Effective configuration for logs and the summary sideband. Credentials are
// intentionally absent: PERF_API_KEY is only injected through the environment.
export function describeIndependentConfig(config) {
  return [
    `independent=true`,
    `formal_benchmark=false`,
    `trial=${config.trial ? 'true' : 'false'}`,
    `mode=${config.mode}`,
    `flow=${config.flow}`,
    `profile=${config.profile}`,
    `stage=${config.stage}`,
    `base=${config.baseUrl}`,
    `rate=${config.rate}/s`,
    `duration=${config.duration}`,
    `preVus=${config.preVus}`,
    `maxVus=${config.maxVus}`,
    `prefix=${config.orderPrefix}`,
    `summary=${config.summaryPath}`,
  ].join(' ');
}

export function independentSummaryMetadata(config) {
  return {
    independent: true,
    formal_benchmark: false,
    trial: config.trial === true,
    mode: config.mode,
    flow: config.flow,
    profile: config.profile,
    stage: config.stage,
    base_url: config.baseUrl,
    rate: config.rate,
    duration: config.duration,
    pre_vus: config.preVus,
    max_vus: config.maxVus,
    order_prefix: config.orderPrefix,
    summary_path: config.summaryPath,
  };
}
