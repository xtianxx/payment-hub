// 同单同参并发场景的 k6 入口。
//
// - warmup：一个 constant-arrival-rate 场景，每个迭代通过 http.batch 对同一
//   订单发两个相同 POST（5 对/秒，20 对）。
// - mixed：background 单 POST 200/秒 + probe 两 POST 的 5 对/秒（150 对），
//   两个场景 startTime=0，同时启动；background 200 RPS 不含探针。
// - 本脚本只证明 k6 并发发送；不声称服务端每对请求实际发生重叠。服务端入口
//   屏障由独立测试控制，不在本场景内。
// - 记录只保留固定白名单/格式字段；不输出响应正文、任意业务错误文本、token
//   或 DSN。严格判定由 same_order_concurrency/audit.py 完成。

import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';

const RECORD_MARKER = 'CORRECTNESS_RECORD ';
const STAGE = __ENV.STAGE || '';
const STAGE_KIND = __ENV.STAGE_KIND || '';
const DURATION = __ENV.DURATION || '';
const DURATION_S = parseDurationSeconds(DURATION);
const BASE_URL = __ENV.BASE_URL || '';
const API_KEY = __ENV.PERF_API_KEY || '';
const SUMMARY_PATH = __ENV.SUMMARY_PATH || '';
const CURRENCY = __ENV.CURRENCY || '';
const AMOUNTS = parseAmounts(__ENV.AMOUNTS || '');
const PAIR_MODE = __ENV.PAIR_MODE || 'same_params';
const SLOT_AMOUNTS = parseAmounts(__ENV.SLOT_AMOUNTS || '100,200');
const PAIR_GROUP = __ENV.PAIR_GROUP || '';
const PAIR_PREFIX = __ENV.PAIR_PREFIX || '';
const PAIR_PLANNED = Number(__ENV.PAIR_PLANNED || '0');
const PAIR_RATE = Number(__ENV.PAIR_RATE || '0');
const PAIR_PRE_VUS = Number(__ENV.PAIR_PRE_VUS || '0');
const PAIR_MAX_VUS = Number(__ENV.PAIR_MAX_VUS || '0');
const BACKGROUND_PREFIX = __ENV.BACKGROUND_PREFIX || '';
const BACKGROUND_PLANNED = Number(__ENV.BACKGROUND_PLANNED || '0');
const BACKGROUND_RATE = Number(__ENV.BACKGROUND_RATE || '0');
const BACKGROUND_PRE_VUS = Number(__ENV.BACKGROUND_PRE_VUS || '0');
const BACKGROUND_MAX_VUS = Number(__ENV.BACKGROUND_MAX_VUS || '0');

const BUSINESS_ERROR_CODES = {
  INVALID_REQUEST: true,
  UNAUTHORIZED: true,
  PAYMENT_NOT_FOUND: true,
  PAYMENT_CONFLICT: true,
  PROCESSING_ERROR: true,
};
const RESULT_VALUES = { SUCCEEDED: true, FAILED: true, UNKNOWN: true };
const UUID_RE = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$/;
const TIMESTAMP_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;

const warmupPairStarted = new Counter('warmup_pair_started');
const warmupPairCompleted = new Counter('warmup_pair_completed');
const warmupRequestCount = new Counter('warmup_request_count');
const warmupBoundarySkipped = new Counter('warmup_boundary_skipped');
const backgroundStarted = new Counter('background_started');
const backgroundCompleted = new Counter('background_completed');
const backgroundRequestCount = new Counter('background_request_count');
const backgroundBoundarySkipped = new Counter('background_boundary_skipped');
const probePairStarted = new Counter('probe_pair_started');
const probePairCompleted = new Counter('probe_pair_completed');
const probeRequestCount = new Counter('probe_request_count');
const probeBoundarySkipped = new Counter('probe_boundary_skipped');

function isInteger(value) {
  return typeof value === 'number' && isFinite(value) && Math.floor(value) === value;
}

function parseDurationSeconds(value) {
  const match = /^([1-9][0-9]*)s$/.exec(value);
  return match ? Number(match[1]) : 0;
}

function parseAmounts(value) {
  const raw = String(value).split(',');
  const amounts = [];
  for (let i = 0; i < raw.length; i += 1) {
    const text = raw[i].trim();
    if (!text) {
      continue;
    }
    const amount = Number(text);
    if (!isInteger(amount)) {
      throw new Error('AMOUNTS must contain integers only');
    }
    amounts.push(amount);
  }
  return amounts;
}

function safeUuid(value) {
  return typeof value === 'string' && UUID_RE.test(value) ? value : null;
}

function safeCurrency(value) {
  if (typeof value !== 'string') {
    return null;
  }
  return value === 'CNY' ? 'CNY' : 'OTHER';
}

function safeResult(value) {
  if (typeof value !== 'string') {
    return null;
  }
  return RESULT_VALUES[value] === true ? value : 'OTHER';
}

function safeTimestamp(value) {
  return typeof value === 'string' && TIMESTAMP_RE.test(value) ? value : null;
}

function own(parsed, key) {
  return !!(parsed && Object.prototype.hasOwnProperty.call(parsed, key));
}

function pairSlotAmounts(seq) {
  if (PAIR_MODE === 'amount_conflict') {
    return seq % 2 === 0
      ? [SLOT_AMOUNTS[0], SLOT_AMOUNTS[1]]
      : [SLOT_AMOUNTS[1], SLOT_AMOUNTS[0]];
  }
  const amount = AMOUNTS[seq % AMOUNTS.length];
  return [amount, amount];
}

function safeBusinessErrorCode(parsed) {
  const raw = parsed && parsed.error && typeof parsed.error.code === 'string'
    ? parsed.error.code
    : null;
  if (raw === null) {
    return null;
  }
  return BUSINESS_ERROR_CODES[raw] === true ? raw : 'OTHER';
}

function pairCounters() {
  if (PAIR_GROUP === 'warmup') {
    return {
      started: warmupPairStarted,
      completed: warmupPairCompleted,
      requests: warmupRequestCount,
      boundary: warmupBoundarySkipped,
    };
  }
  return {
    started: probePairStarted,
    completed: probePairCompleted,
    requests: probeRequestCount,
    boundary: probeBoundarySkipped,
  };
}

function requestParams(role, body) {
  return {
    method: 'POST',
    url: `${BASE_URL}/api/v1/payments`,
    body,
    params: {
      headers: {
        'Authorization': `Bearer ${API_KEY}`,
        'Content-Type': 'application/json',
        'Accept': 'application/json',
      },
      timeout: '5s',
      redirects: 0,
      throw: false,
      tags: { stage: STAGE, role },
    },
  };
}

function parseResponse(
  res, role, group, seq, slot, orderNo, plannedAmount, startedAtMs, finishedAtMs,
) {
  const safeRes = res && typeof res === 'object'
    ? res
    : { status: 0, error_code: 0, headers: {} };
  const gotResponse = safeRes.status !== 0;
  let parsed = null;
  let parseOK = false;
  if (gotResponse && typeof safeRes.json === 'function') {
    try {
      const candidate = safeRes.json();
      parseOK = candidate !== null && typeof candidate === 'object' && !Array.isArray(candidate);
      if (parseOK) {
        parsed = candidate;
      }
    } catch (error) {
      parseOK = false;
      parsed = null;
    }
  }
  const paymentPresent = own(parsed, 'payment');
  const payment = paymentPresent && typeof parsed.payment === 'object' && parsed.payment !== null
    ? parsed.payment
    : null;
  const issuesPresent = own(parsed, 'issues');
  const issues = parsed && Array.isArray(parsed.issues) ? parsed.issues : null;
  const hasIssues = issuesPresent && (!issues || issues.length > 0);
  const unconfirmedIssue = !!(issues && issues.length > 0 &&
    issues.every((issue) => issue && issue.code === 'MOCK_RESULT_UNCONFIRMED'));
  const otherIssue = !!(issuesPresent && (!issues ||
    issues.some((issue) => !issue || issue.code !== 'MOCK_RESULT_UNCONFIRMED')));
  const responseOrderNo = payment && typeof payment.business_order_no === 'string'
    ? payment.business_order_no
    : null;
  const paymentId = payment ? safeUuid(payment.payment_id) : null;
  const location = safeRes.headers && (safeRes.headers['Location'] || safeRes.headers['location'])
    ? (safeRes.headers['Location'] || safeRes.headers['location'])
    : '';
  const expectedLocation = paymentId ? '/api/v1/payments/' + paymentId : '';
  const locationOK = safeRes.status === 201
    ? location === expectedLocation
    : location === '';
  const record = {
    role,
    group,
    seq,
    slot,
    order_no: orderNo,
    planned_amount: plannedAmount,
    status: safeRes.status,
    response_received: gotResponse,
    parse_ok: parseOK,
    location_present: location !== '',
    location_ok: locationOK,
    payment_present: paymentPresent,
    business_order_no: responseOrderNo === orderNo
      ? orderNo
      : (responseOrderNo === null ? null : 'OTHER'),
    payment_id: paymentId,
    amount: payment && isInteger(payment.amount) ? payment.amount : null,
    currency: payment ? safeCurrency(payment.currency) : null,
    result: payment ? safeResult(payment.result) : null,
    confirmed_at: payment ? safeTimestamp(payment.confirmed_at) : null,
    request_id: parsed ? safeUuid(parsed.request_id) : null,
    issues_present: issuesPresent,
    has_issues: hasIssues,
    unconfirmed_issue: unconfirmedIssue,
    other_issue: otherIssue,
    error_present: own(parsed, 'error'),
    business_error_code: safeBusinessErrorCode(parsed),
    transport_error_code: !gotResponse && typeof safeRes.error_code === 'number'
      ? safeRes.error_code
      : null,
    started_at_ms: startedAtMs,
    finished_at_ms: finishedAtMs,
  };
  console.log(RECORD_MARKER + JSON.stringify(record));
  return record;
}

function pairBoundary(seq) {
  const counters = pairCounters();
  counters.boundary.add(1, { stage: STAGE, group: PAIR_GROUP });
  console.log('CORRECTNESS_BOUNDARY ' + JSON.stringify({
    stage: STAGE, group: PAIR_GROUP, seq,
  }));
}

export function probeIteration() {
  const counters = pairCounters();
  const seq = exec.scenario.iterationInTest;
  if (!isInteger(seq) || seq < 0) {
    throw new Error('probe iteration sequence is invalid');
  }
  if (seq >= PAIR_PLANNED) {
    pairBoundary(seq);
    return;
  }
  counters.started.add(1, { stage: STAGE, group: PAIR_GROUP });
  const orderNo = PAIR_PREFIX + String(seq).padStart(8, '0');
  const amounts = pairSlotAmounts(seq);
  const bodies = [
    JSON.stringify({
      business_order_no: orderNo,
      amount: amounts[0],
      currency: CURRENCY,
    }),
    JSON.stringify({
      business_order_no: orderNo,
      amount: amounts[1],
      currency: CURRENCY,
    }),
  ];
  const startedAtMs = Date.now();
  let responses = [];
  try {
    responses = http.batch([
      requestParams(PAIR_GROUP, bodies[0]),
      requestParams(PAIR_GROUP, bodies[1]),
    ]) || [];
  } catch (error) {
    responses = [];
  }
  const finishedAtMs = Date.now();
  counters.requests.add(2, { stage: STAGE, group: PAIR_GROUP });
  for (let slot = 0; slot < 2; slot += 1) {
    parseResponse(
      responses[slot], PAIR_GROUP, PAIR_GROUP, seq, slot, orderNo,
      amounts[slot], startedAtMs, finishedAtMs,
    );
  }
  counters.completed.add(1, { stage: STAGE, group: PAIR_GROUP });
}

export function backgroundIteration() {
  const seq = exec.scenario.iterationInTest;
  if (!isInteger(seq) || seq < 0) {
    throw new Error('background iteration sequence is invalid');
  }
  if (seq >= BACKGROUND_PLANNED) {
    backgroundBoundarySkipped.add(1, { stage: STAGE, group: 'background' });
    console.log('CORRECTNESS_BOUNDARY ' + JSON.stringify({
      stage: STAGE, group: 'background', seq,
    }));
    return;
  }
  backgroundStarted.add(1, { stage: STAGE, group: 'background' });
  const orderNo = BACKGROUND_PREFIX + String(seq).padStart(8, '0');
  const amount = AMOUNTS[seq % AMOUNTS.length];
  const body = JSON.stringify({
    business_order_no: orderNo,
    amount,
    currency: CURRENCY,
  });
  const startedAtMs = Date.now();
  let res;
  try {
    const request = requestParams('background', body);
    res = http.post(request.url, request.body, request.params);
  } catch (error) {
    res = { status: 0, error_code: 0, headers: {} };
  }
  const finishedAtMs = Date.now();
  backgroundRequestCount.add(1, { stage: STAGE, group: 'background' });
  parseResponse(
    res, 'background', 'background', seq, 0, orderNo,
    amount, startedAtMs, finishedAtMs,
  );
  backgroundCompleted.add(1, { stage: STAGE, group: 'background' });
}

export const options = (() => {
  if (STAGE_KIND === 'warmup') {
    return {
      scenarios: {
        warmup_pairs: {
          executor: 'constant-arrival-rate',
          rate: PAIR_RATE,
          timeUnit: '1s',
          duration: DURATION,
          preAllocatedVUs: PAIR_PRE_VUS,
          maxVUs: PAIR_MAX_VUS,
          exec: 'probeIteration',
          gracefulStop: '10s',
        },
      },
      noConnectionReuse: false,
    };
  }
  return {
    scenarios: {
      background: {
        executor: 'constant-arrival-rate',
        rate: BACKGROUND_RATE,
        timeUnit: '1s',
        duration: DURATION,
        preAllocatedVUs: BACKGROUND_PRE_VUS,
        maxVUs: BACKGROUND_MAX_VUS,
        exec: 'backgroundIteration',
        startTime: '0s',
        gracefulStop: '10s',
      },
      probe_pairs: {
        executor: 'constant-arrival-rate',
        rate: PAIR_RATE,
        timeUnit: '1s',
        duration: DURATION,
        preAllocatedVUs: PAIR_PRE_VUS,
        maxVUs: PAIR_MAX_VUS,
        exec: 'probeIteration',
        startTime: '0s',
        gracefulStop: '10s',
      },
    },
    noConnectionReuse: false,
  };
})();

export function setup() {
  if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(BASE_URL)) {
    throw new Error('BASE_URL must be a fixed loopback http://127.0.0.1:<port> URL');
  }
  if (!API_KEY) {
    throw new Error('PERF_API_KEY is required');
  }
  if (!/^[A-Za-z0-9]{1,40}$/.test(PAIR_PREFIX) ||
      !/^[A-Za-z0-9]{1,40}$/.test(BACKGROUND_PREFIX)) {
    throw new Error('order prefixes must be 1..40 alphanumeric characters');
  }
  if (!/^[A-Za-z0-9_-]{1,32}$/.test(STAGE) ||
      (STAGE_KIND !== 'warmup' && STAGE_KIND !== 'mixed')) {
    throw new Error('stage kind/name is invalid');
  }
  if (!isInteger(DURATION_S) || DURATION_S < 1 || DURATION_S > 60) {
    throw new Error('DURATION must be <1..60>s');
  }
  if (!isInteger(PAIR_RATE) || PAIR_RATE < 1 || PAIR_RATE > 400 ||
      !isInteger(PAIR_PLANNED) || PAIR_PLANNED !== PAIR_RATE * DURATION_S) {
    throw new Error('pair rate/planned is invalid');
  }
  if (!isInteger(PAIR_PRE_VUS) || !isInteger(PAIR_MAX_VUS) ||
      PAIR_PRE_VUS < 1 || PAIR_MAX_VUS < PAIR_PRE_VUS || PAIR_MAX_VUS > 128) {
    throw new Error('pair VUs are invalid');
  }
  if (STAGE_KIND === 'mixed') {
    if (!isInteger(BACKGROUND_RATE) || BACKGROUND_RATE < 1 || BACKGROUND_RATE > 400 ||
        !isInteger(BACKGROUND_PLANNED) ||
        BACKGROUND_PLANNED !== BACKGROUND_RATE * DURATION_S) {
      throw new Error('background rate/planned is invalid');
    }
    if (!isInteger(BACKGROUND_PRE_VUS) || !isInteger(BACKGROUND_MAX_VUS) ||
        BACKGROUND_PRE_VUS < 1 || BACKGROUND_MAX_VUS < BACKGROUND_PRE_VUS ||
        BACKGROUND_MAX_VUS > 128) {
      throw new Error('background VUs are invalid');
    }
  } else if (BACKGROUND_PLANNED !== 0 || BACKGROUND_RATE !== 0) {
    throw new Error('warmup stage must not run background');
  }
  if (PAIR_MODE !== 'same_params' && PAIR_MODE !== 'amount_conflict') {
    throw new Error('PAIR_MODE must be same_params or amount_conflict');
  }
  if (AMOUNTS.length === 0) {
    throw new Error('AMOUNTS must not be empty');
  }
  for (let i = 0; i < AMOUNTS.length; i += 1) {
    if (AMOUNTS[i] < 1 || AMOUNTS[i] > 1000000) {
      throw new Error('each AMOUNTS value must be in [1, 1000000]');
    }
  }
  if (PAIR_MODE === 'amount_conflict') {
    if (SLOT_AMOUNTS.length !== 2 || SLOT_AMOUNTS[0] === SLOT_AMOUNTS[1]) {
      throw new Error('SLOT_AMOUNTS must contain two distinct integers');
    }
    for (let i = 0; i < SLOT_AMOUNTS.length; i += 1) {
      if (SLOT_AMOUNTS[i] < 1 || SLOT_AMOUNTS[i] > 1000000) {
        throw new Error('each SLOT_AMOUNTS value must be in [1, 1000000]');
      }
    }
  }
  if (CURRENCY !== 'CNY') {
    throw new Error('CURRENCY must be CNY');
  }
  if (!SUMMARY_PATH) {
    throw new Error('SUMMARY_PATH is required');
  }
  console.log(
    `same-order concurrency setup stage=${STAGE} kind=${STAGE_KIND} ` +
    `mode=${PAIR_MODE} duration=${DURATION} pair_group=${PAIR_GROUP}`,
  );
}

function pickCount(data, name) {
  const metric = data && data.metrics ? data.metrics[name] : null;
  if (!metric || typeof metric !== 'object' || !metric.values ||
      typeof metric.values !== 'object' || typeof metric.values.count !== 'number') {
    return null;
  }
  return { count: metric.values.count };
}

export function handleSummary(data) {
  return {
    [SUMMARY_PATH]: JSON.stringify({
      schema: 'payment-hub.correctness.k6.v1',
      stage: STAGE,
      metrics: {
        warmup_pair_started: pickCount(data, 'warmup_pair_started'),
        warmup_pair_completed: pickCount(data, 'warmup_pair_completed'),
        warmup_request_count: pickCount(data, 'warmup_request_count'),
        warmup_boundary_skipped: pickCount(data, 'warmup_boundary_skipped'),
        background_started: pickCount(data, 'background_started'),
        background_completed: pickCount(data, 'background_completed'),
        background_request_count: pickCount(data, 'background_request_count'),
        background_boundary_skipped: pickCount(data, 'background_boundary_skipped'),
        probe_pair_started: pickCount(data, 'probe_pair_started'),
        probe_pair_completed: pickCount(data, 'probe_pair_completed'),
        probe_request_count: pickCount(data, 'probe_request_count'),
        probe_boundary_skipped: pickCount(data, 'probe_boundary_skipped'),
        iterations: pickCount(data, 'iterations'),
        http_reqs: pickCount(data, 'http_reqs'),
        dropped_iterations: pickCount(data, 'dropped_iterations'),
      },
    }, null, 2) + '\n',
  };
}
