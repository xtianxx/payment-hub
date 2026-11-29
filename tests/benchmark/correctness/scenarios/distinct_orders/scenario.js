// 正确性场景 distinct_orders 的 k6 入口。
//
// 约束：
// - 固定到达率由调用方给定；每个迭代只发起一次 POST，不循环、不重试、不批量。
// - 订单号 = 固定前缀 + 8 位十进制迭代序号；每个计划订单只允许出现一次。
// - 金额来自场景的已知 Mock 成功整数列表；币种固定 CNY。
// - 每个迭代只向 stdout 的受控 console 输出一行 CORRECTNESS_RECORD JSON；
//   不输出响应正文、Authorization、API key 或 DSN。
// - 本脚本不设置 thresholds。k6 正常退出不等于正确性通过，严格判定由
//   distinct_orders/audit.py 完成。

import http from 'k6/http';
import exec from 'k6/execution';
import { Counter } from 'k6/metrics';

const RECORD_MARKER = 'CORRECTNESS_RECORD ';
const STAGE = __ENV.STAGE || '';
const RATE = Number(__ENV.RATE || '0');
const DURATION = __ENV.DURATION || '';
const DURATION_S = parseDurationSeconds(DURATION);
const PLANNED = Number(__ENV.PLANNED || '0');
const BASE_URL = __ENV.BASE_URL || '';
const API_KEY = __ENV.PERF_API_KEY || '';
const ORDER_PREFIX = __ENV.ORDER_PREFIX || '';
const CURRENCY = __ENV.CURRENCY || '';
const PRE_VUS = Number(__ENV.PRE_VUS || '0');
const MAX_VUS = Number(__ENV.MAX_VUS || '0');
const SUMMARY_PATH = __ENV.SUMMARY_PATH || '';
const AMOUNTS = parseAmounts(__ENV.AMOUNTS || '');

const BUSINESS_ERROR_CODES = {
  INVALID_REQUEST: true,
  UNAUTHORIZED: true,
  PAYMENT_NOT_FOUND: true,
  PAYMENT_CONFLICT: true,
  PROCESSING_ERROR: true,
};

const iterationStarted = new Counter('payment_iteration_started');
const iterationCompleted = new Counter('payment_iteration_completed');
const boundarySkipped = new Counter('payment_boundary_skipped');

function isInteger(value) {
  return typeof value === 'number' && isFinite(value) && Math.floor(value) === value;
}

const UUID_RE = /^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-4[0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$/;
const TIMESTAMP_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;
const RESULT_VALUES = { SUCCEEDED: true, FAILED: true, UNKNOWN: true };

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

export const options = {
  scenarios: {
    [STAGE]: {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: PRE_VUS,
      maxVUs: MAX_VUS,
      gracefulStop: '10s',
    },
  },
  // 不使用 thresholds：正确性由 Python 审计按精确集合判定，k6 退出码不能代替。
  noConnectionReuse: false,
};

export function setup() {
  if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(BASE_URL)) {
    throw new Error('BASE_URL must be a fixed loopback http://127.0.0.1:<port> URL');
  }
  if (!API_KEY) {
    throw new Error('PERF_API_KEY is required');
  }
  if (!/^[A-Za-z0-9]{1,40}$/.test(ORDER_PREFIX)) {
    throw new Error('ORDER_PREFIX must be 1..40 alphanumeric characters');
  }
  if (!/^[A-Za-z0-9_-]{1,32}$/.test(STAGE)) {
    throw new Error('STAGE must be 1..32 [A-Za-z0-9_-]');
  }
  if (!isInteger(RATE) || RATE < 1 || RATE > 400) {
    throw new Error('RATE must be an integer in [1, 400]');
  }
  if (!isInteger(DURATION_S) || DURATION_S < 1 || DURATION_S > 60) {
    throw new Error('DURATION must be <1..60>s');
  }
  if (!isInteger(PLANNED) || PLANNED !== RATE * DURATION_S) {
    throw new Error('PLANNED must equal RATE * DURATION seconds');
  }
  if (!isInteger(PRE_VUS) || !isInteger(MAX_VUS) ||
      PRE_VUS < 1 || MAX_VUS < PRE_VUS || MAX_VUS > 128) {
    throw new Error('VUs must satisfy 1 <= PRE_VUS <= MAX_VUS <= 128');
  }
  if (AMOUNTS.length === 0) {
    throw new Error('AMOUNTS must not be empty');
  }
  for (let i = 0; i < AMOUNTS.length; i += 1) {
    if (AMOUNTS[i] < 1 || AMOUNTS[i] > 1000000) {
      throw new Error('each AMOUNTS value must be in [1, 1000000]');
    }
  }
  if (CURRENCY !== 'CNY') {
    throw new Error('CURRENCY must be CNY');
  }
  if (!SUMMARY_PATH) {
    throw new Error('SUMMARY_PATH is required');
  }
  console.log(
    `correctness setup stage=${STAGE} rate=${RATE}/s duration=${DURATION} ` +
    `planned=${PLANNED} prefix=${ORDER_PREFIX}`,
  );
}

export default function () {
  const seq = exec.scenario.iterationInTest;
  if (!isInteger(seq) || seq < 0) {
    throw new Error('iteration sequence is invalid');
  }
  // k6 的 constant-arrival-rate 在 duration 边界或调度追赶时可能多发一个
  // 迭代；该迭代不属于支付计划，不发起 HTTP、不写支付记录，只显式计数并
  // 跳过。它不是容差，也不会进入计划/HTTP/DB 的订单集合。
  if (seq >= PLANNED) {
    boundarySkipped.add(1, { stage: STAGE });
    console.log('CORRECTNESS_BOUNDARY ' + JSON.stringify({ stage: STAGE, seq }));
    return;
  }
  // 起发计数只统计计划内的支付迭代；与完成、HTTP、数据库分别留证。
  iterationStarted.add(1);
  const orderNo = ORDER_PREFIX + String(seq).padStart(8, '0');
  const amount = AMOUNTS[seq % AMOUNTS.length];
  const body = JSON.stringify({
    business_order_no: orderNo,
    amount,
    currency: CURRENCY,
  });

  let res;
  try {
    res = http.post(`${BASE_URL}/api/v1/payments`, body, {
      headers: {
        'Authorization': `Bearer ${API_KEY}`,
        'Content-Type': 'application/json',
        'Accept': 'application/json',
      },
      timeout: '5s',
      redirects: 0,
      throw: false,
      tags: { stage: STAGE },
    });
  } catch (error) {
    // 极端情况下 k6 仍可能抛出；只记录固定分类，不记录原始异常文本。
    res = { status: 0, error_code: 0 };
  }

  const gotResponse = res.status !== 0;
  let parsed = null;
  let parseOK = false;
  if (gotResponse) {
    try {
      const candidate = res.json();
      parseOK = candidate !== null && typeof candidate === 'object' && !Array.isArray(candidate);
      if (parseOK) {
        parsed = candidate;
      }
    } catch (error) {
      parseOK = false;
      parsed = null;
    }
  }

  const payment = parsed && typeof parsed.payment === 'object' && parsed.payment !== null
    ? parsed.payment
    : null;
  const issues = parsed && Array.isArray(parsed.issues) ? parsed.issues : null;
  const hasIssues = !!(parsed && Object.prototype.hasOwnProperty.call(parsed, 'issues') &&
    (!issues || issues.length > 0));
  const rawErrorCode = parsed && parsed.error && typeof parsed.error.code === 'string'
    ? parsed.error.code
    : null;
  const businessErrorCode = rawErrorCode === null
    ? null
    : (BUSINESS_ERROR_CODES[rawErrorCode] === true ? rawErrorCode : 'OTHER');

  const responseOrderNo = payment && typeof payment.business_order_no === 'string'
    ? payment.business_order_no
    : null;

  const record = {
    seq,
    order_no: orderNo,
    status: res.status,
    response_received: gotResponse,
    parse_ok: parseOK,
    business_order_no: responseOrderNo === orderNo
      ? orderNo
      : (responseOrderNo === null ? null : 'OTHER'),
    payment_id: payment ? safeUuid(payment.payment_id) : null,
    amount: payment && isInteger(payment.amount) ? payment.amount : null,
    currency: payment ? safeCurrency(payment.currency) : null,
    result: payment ? safeResult(payment.result) : null,
    confirmed_at: payment ? safeTimestamp(payment.confirmed_at) : null,
    request_id: parsed ? safeUuid(parsed.request_id) : null,
    has_issues: hasIssues,
    business_error_code: businessErrorCode,
    transport_error_code: !gotResponse && typeof res.error_code === 'number'
      ? res.error_code
      : null,
  };

  // 每个迭代一行；调用方只解析该固定标记后的 JSON。业务错误 code 只保留
  // 固定白名单或 OTHER，不落服务端任意文本。
  console.log(RECORD_MARKER + JSON.stringify(record));
  iterationCompleted.add(1, { stage: STAGE });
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
  const summary = {
    schema: 'payment-hub.correctness.k6.v1',
    stage: STAGE,
    metrics: {
      iterations: pickCount(data, 'iterations'),
      http_reqs: pickCount(data, 'http_reqs'),
      dropped_iterations: pickCount(data, 'dropped_iterations'),
      payment_iteration_started: pickCount(data, 'payment_iteration_started'),
      payment_iteration_completed: pickCount(data, 'payment_iteration_completed'),
      payment_boundary_skipped: pickCount(data, 'payment_boundary_skipped'),
    },
  };
  return {
    [SUMMARY_PATH]: JSON.stringify(summary, null, 2) + '\n',
  };
}
