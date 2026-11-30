// Mock 提交答复丢失恢复验证的 k6 入口。
//
// 两种答复丢失语义共用本脚本：
// - 渠道答复丢失（MODE=target/fault/mixed）：首次 POST 被服务端隐藏答复，
//   target 模式顺序发 POST（201 UNKNOWN）、POST（同参重放）、GET（按业务单号查单）；
//   fault 只发首次 POST，供第二轮在背景开始前复用；mixed 背景 200 个不同新订单/秒
//   × 30s（6000 笔），并在 10s 时由单 VU 对目标单发同参重放 POST + GET 查单。
// - 客户端 HTTP 响应丢失（MODE=client_single/client_mixed）：首次 POST 由本地
//   代理在完整收到真实 201 SUCCEEDED 后向 k6 发零字节并断连，k6 必须观察到真实
//   transport failure；随后同单同参 POST 返回 200 SUCCEEDED、GET 返回 200。
//   client_mixed 的背景与 client_single 的探针均走同一真实应用实例。
//
// 本脚本只证明 k6 实际发出的请求和收到的响应；服务端入口/故障注入由 Go 集成
// 测试控制：渠道答复丢失轮使用现有私有 UDS COMMIT 屏障，客户端响应丢失轮使用
// 本地零字节断开代理，均不在本脚本内。
// 记录只保留固定白名单字段和格式，不输出响应正文、业务错误文本、token 或 DSN。
// 严格判定在 tests/k6_recovery_test.go 中完成。

import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';

const RECORD_MARKER = 'K6_RECOVERY_RECORD ';
const MODE = __ENV.MODE || '';
const BASE_URL = __ENV.BASE_URL || '';
const API_KEY = __ENV.PERF_API_KEY || '';
const BACKGROUND_BASE_URL = __ENV.BACKGROUND_BASE_URL || '';
const BACKGROUND_API_KEY = __ENV.BACKGROUND_API_KEY || '';
const SUMMARY_PATH = __ENV.SUMMARY_PATH || '';
const CURRENCY = __ENV.CURRENCY || '';
const TARGET_ORDER_NO = __ENV.TARGET_ORDER_NO || '';
const TARGET_AMOUNT = Number(__ENV.TARGET_AMOUNT || '0');
const BACKGROUND_PREFIX = __ENV.BACKGROUND_PREFIX || '';
const BACKGROUND_PLANNED = Number(__ENV.BACKGROUND_PLANNED || '0');
const BACKGROUND_RATE = Number(__ENV.BACKGROUND_RATE || '0');
const BACKGROUND_DURATION = __ENV.BACKGROUND_DURATION || '';
const BACKGROUND_PRE_VUS = Number(__ENV.BACKGROUND_PRE_VUS || '128');
const BACKGROUND_MAX_VUS = Number(__ENV.BACKGROUND_MAX_VUS || '128');
const PROBE_START = __ENV.PROBE_START || '10s';
const AMOUNTS = parseAmounts(__ENV.AMOUNTS || '');
const DURATION_S = parseDurationSeconds(BACKGROUND_DURATION);

const BUSINESS_ERROR_CODES = {
  INVALID_REQUEST: true,
  UNAUTHORIZED: true,
  PAYMENT_NOT_FOUND: true,
  PAYMENT_CONFLICT: true,
  PROCESSING_ERROR: true,
};
const ISSUE_CODES = {
  MOCK_RESULT_UNCONFIRMED: true,
  MOCK_RESULT_NOT_FOUND: true,
  MOCK_EVIDENCE_REJECTED: true,
  RESULT_SAVE_ERROR: true,
  TRACE_SAVE_ERROR: true,
};
const RESULT_VALUES = { SUCCEEDED: true, FAILED: true, UNKNOWN: true };
const UUID_RE = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$/;
const TIMESTAMP_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;
const ORDER_RE = /^[A-Za-z0-9_-]{1,64}$/;

const records = [];
const backgroundStarted = new Counter('background_started');
const backgroundCompleted = new Counter('background_completed');
const backgroundRequestCount = new Counter('background_request_count');
const backgroundBoundarySkipped = new Counter('background_boundary_skipped');
const probeStarted = new Counter('probe_started');
const probeCompleted = new Counter('probe_completed');
const probeRequestCount = new Counter('probe_request_count');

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

function own(parsed, key) {
  return !!(parsed && Object.prototype.hasOwnProperty.call(parsed, key));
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

function safeBusinessErrorCode(parsed) {
  const raw = parsed && parsed.error && typeof parsed.error.code === 'string'
    ? parsed.error.code
    : null;
  return raw !== null && BUSINESS_ERROR_CODES[raw] === true ? raw : null;
}

function safeIssues(parsed) {
  if (!parsed || !Array.isArray(parsed.issues)) {
    return [];
  }
  const codes = [];
  for (let i = 0; i < parsed.issues.length; i += 1) {
    const code = parsed.issues[i] && parsed.issues[i].code;
    codes.push(ISSUE_CODES[code] === true ? code : 'OTHER');
  }
  return codes;
}

function requestParams(apiKey, role) {
  return {
    headers: {
      'Authorization': `Bearer ${apiKey}`,
      'Content-Type': 'application/json',
      'Accept': 'application/json',
    },
    timeout: '5s',
    redirects: 0,
    throw: false,
    tags: { mode: MODE, role },
  };
}

function postOrder(baseUrl, apiKey, role, orderNo, amount) {
  return http.post(
    `${baseUrl}/api/v1/payments`,
    JSON.stringify({
      business_order_no: orderNo,
      amount,
      currency: CURRENCY,
    }),
    requestParams(apiKey, role),
  );
}

function getOrder(baseUrl, apiKey, role, orderNo) {
  return http.get(
    `${baseUrl}/api/v1/payments?business_order_no=${encodeURIComponent(orderNo)}`,
    requestParams(apiKey, role),
  );
}

function recordResponse(role, orderNo, plannedAmount, res, startedAtMs, finishedAtMs) {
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
  const responseOrderNo = payment && typeof payment.business_order_no === 'string'
    ? payment.business_order_no
    : null;
  const paymentId = payment ? safeUuid(payment.payment_id) : null;
  const headers = safeRes.headers && typeof safeRes.headers === 'object' ? safeRes.headers : {};
  const location = headers['Location'] || headers['location'] || '';
  const expectedLocation = paymentId ? `/api/v1/payments/${paymentId}` : '';
  const record = {
    role,
    order_no: responseOrderNo === orderNo ? orderNo : 'OTHER',
    planned_amount: plannedAmount,
    status: safeRes.status,
    response_received: gotResponse,
    parse_ok: parseOK,
    payment_present: paymentPresent,
    payment_id: paymentId,
    amount: payment && isInteger(payment.amount) ? payment.amount : null,
    currency: payment ? safeCurrency(payment.currency) : null,
    result: payment ? safeResult(payment.result) : null,
    confirmed_at: payment ? safeTimestamp(payment.confirmed_at) : null,
    request_id: parsed ? safeUuid(parsed.request_id) : null,
    issues: safeIssues(parsed),
    issues_present: own(parsed, 'issues'),
    error_present: own(parsed, 'error'),
    business_error_code: safeBusinessErrorCode(parsed),
    location_ok: safeRes.status === 201 ? location === expectedLocation : location === '',
    transport_error_code: !gotResponse && typeof safeRes.error_code === 'number'
      ? safeRes.error_code
      : null,
    started_at_ms: startedAtMs,
    finished_at_ms: finishedAtMs,
  };
  records.push(record);
  console.log(RECORD_MARKER + JSON.stringify(record));
  return record;
}

export function targetFlow() {
  let started = Date.now();
  let res = postOrder(BASE_URL, API_KEY, 'target_submit', TARGET_ORDER_NO, TARGET_AMOUNT);
  recordResponse('target_submit', TARGET_ORDER_NO, TARGET_AMOUNT, res, started, Date.now());
  if (MODE === 'fault') {
    return;
  }

  started = Date.now();
  res = postOrder(BASE_URL, API_KEY, 'target_replay', TARGET_ORDER_NO, TARGET_AMOUNT);
  recordResponse('target_replay', TARGET_ORDER_NO, TARGET_AMOUNT, res, started, Date.now());

  started = Date.now();
  res = getOrder(BASE_URL, API_KEY, 'target_query', TARGET_ORDER_NO);
  recordResponse('target_query', TARGET_ORDER_NO, TARGET_AMOUNT, res, started, Date.now());
}

export function backgroundIteration() {
  const seq = exec.scenario.iterationInTest;
  if (!isInteger(seq) || seq < 0) {
    throw new Error('background iteration sequence is invalid');
  }
  if (seq >= BACKGROUND_PLANNED) {
    backgroundBoundarySkipped.add(1);
    console.log('K6_RECOVERY_BOUNDARY ' + JSON.stringify({ group: 'background', seq }));
    return;
  }
  backgroundStarted.add(1);
  const orderNo = BACKGROUND_PREFIX + String(seq).padStart(8, '0');
  const amount = AMOUNTS[seq % AMOUNTS.length];
  const started = Date.now();
  const res = postOrder(BACKGROUND_BASE_URL, BACKGROUND_API_KEY, 'background', orderNo, amount);
  const finished = Date.now();
  backgroundRequestCount.add(1);
  recordResponse('background', orderNo, amount, res, started, finished);
  backgroundCompleted.add(1);
}

export function probeFlow() {
  probeStarted.add(1);
  const clientReplyLoss = MODE === 'client_mixed';
  let started = Date.now();
  let res;
  if (clientReplyLoss) {
    res = postOrder(BASE_URL, API_KEY, 'target_submit', TARGET_ORDER_NO, TARGET_AMOUNT);
    recordResponse('target_submit', TARGET_ORDER_NO, TARGET_AMOUNT, res, started, Date.now());
    started = Date.now();
  }
  res = postOrder(BASE_URL, API_KEY, 'target_replay', TARGET_ORDER_NO, TARGET_AMOUNT);
  recordResponse('target_replay', TARGET_ORDER_NO, TARGET_AMOUNT, res, started, Date.now());

  started = Date.now();
  res = getOrder(BASE_URL, API_KEY, 'target_query', TARGET_ORDER_NO);
  recordResponse('target_query', TARGET_ORDER_NO, TARGET_AMOUNT, res, started, Date.now());
  probeRequestCount.add(clientReplyLoss ? 3 : 2);
  probeCompleted.add(1);
}

export const options = (() => {
  if (MODE === 'target' || MODE === 'fault' || MODE === 'client_single') {
    return {
      scenarios: {
        target: {
          executor: 'per-vu-iterations',
          vus: 1,
          iterations: 1,
          exec: 'targetFlow',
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
        duration: BACKGROUND_DURATION,
        preAllocatedVUs: BACKGROUND_PRE_VUS,
        maxVUs: BACKGROUND_MAX_VUS,
        exec: 'backgroundIteration',
        startTime: '0s',
        gracefulStop: '10s',
      },
      probe: {
        executor: 'per-vu-iterations',
        vus: 1,
        iterations: 1,
        startTime: PROBE_START,
        exec: 'probeFlow',
        gracefulStop: '10s',
      },
    },
    noConnectionReuse: false,
  };
})();

export function setup() {
  if (MODE !== 'target' && MODE !== 'fault' && MODE !== 'mixed' &&
      MODE !== 'client_single' && MODE !== 'client_mixed') {
    throw new Error('MODE must be target, fault, mixed, client_single or client_mixed');
  }
  if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(BASE_URL)) {
    throw new Error('BASE_URL must be a fixed loopback http://127.0.0.1:<port> URL');
  }
  if (!API_KEY) {
    throw new Error('PERF_API_KEY is required');
  }
  if (!SUMMARY_PATH) {
    throw new Error('SUMMARY_PATH is required');
  }
  if (CURRENCY !== 'CNY') {
    throw new Error('CURRENCY must be CNY');
  }
  if (!ORDER_RE.test(TARGET_ORDER_NO)) {
    throw new Error('TARGET_ORDER_NO must be 1..64 alphanumeric/underscore/dash');
  }
  if (!isInteger(TARGET_AMOUNT) || TARGET_AMOUNT < 1 || TARGET_AMOUNT > 1000000) {
    throw new Error('TARGET_AMOUNT must be an integer in [1, 1000000]');
  }
  if (MODE === 'mixed' || MODE === 'client_mixed') {
    if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(BACKGROUND_BASE_URL)) {
      throw new Error('BACKGROUND_BASE_URL must be a fixed loopback http://127.0.0.1:<port> URL');
    }
    if (!BACKGROUND_API_KEY) {
      throw new Error('BACKGROUND_API_KEY is required');
    }
    if (BACKGROUND_BASE_URL === BASE_URL) {
      throw new Error('target and background URLs must be different');
    }
    if (!ORDER_RE.test(BACKGROUND_PREFIX)) {
      throw new Error('BACKGROUND_PREFIX must be 1..64 alphanumeric/underscore/dash');
    }
    if (!isInteger(BACKGROUND_RATE) || BACKGROUND_RATE !== 200) {
      throw new Error('BACKGROUND_RATE must be 200');
    }
    if (!isInteger(DURATION_S) || DURATION_S !== 30) {
      throw new Error('BACKGROUND_DURATION must be 30s');
    }
    if (!isInteger(BACKGROUND_PLANNED) || BACKGROUND_PLANNED !== BACKGROUND_RATE * DURATION_S) {
      throw new Error('BACKGROUND_PLANNED must equal rate x duration');
    }
    if (BACKGROUND_PRE_VUS < 1 || BACKGROUND_MAX_VUS < BACKGROUND_PRE_VUS || BACKGROUND_MAX_VUS > 128) {
      throw new Error('background VUs are invalid');
    }
    if (PROBE_START !== '10s') {
      throw new Error('PROBE_START must be 10s');
    }
    if (AMOUNTS.length === 0) {
      throw new Error('AMOUNTS must not be empty');
    }
    for (let i = 0; i < AMOUNTS.length; i += 1) {
      if (!isInteger(AMOUNTS[i]) || AMOUNTS[i] < 1 || AMOUNTS[i] > 1000000) {
        throw new Error('each AMOUNTS value must be in [1, 1000000]');
      }
    }
  }
  console.log(`k6 recovery setup mode=${MODE} target=${TARGET_ORDER_NO}`);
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
  const payload = {
    schema: 'payment-hub.k6-recovery.v1',
    mode: MODE,
    target_order_no: TARGET_ORDER_NO,
    target_amount: TARGET_AMOUNT,
    metrics: {
      background_started: pickCount(data, 'background_started'),
      background_completed: pickCount(data, 'background_completed'),
      background_request_count: pickCount(data, 'background_request_count'),
      background_boundary_skipped: pickCount(data, 'background_boundary_skipped'),
      probe_started: pickCount(data, 'probe_started'),
      probe_completed: pickCount(data, 'probe_completed'),
      probe_request_count: pickCount(data, 'probe_request_count'),
      iterations: pickCount(data, 'iterations'),
      http_reqs: pickCount(data, 'http_reqs'),
      dropped_iterations: pickCount(data, 'dropped_iterations'),
    },
  };
  return {
    [SUMMARY_PATH]: JSON.stringify(payload) + '\n',
  };
}
