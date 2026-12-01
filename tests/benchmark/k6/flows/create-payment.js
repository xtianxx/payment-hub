// Shared create-payment request, metrics, and checks.
//
// The formal entry (tests/benchmark/payment_create.js) and the independent
// smoke/short-trial entries both call createPaymentIteration(). Metric names,
// tags, order-number construction, and check names are kept exactly as the
// formal benchmark defined them. The strict threshold set is only used by the
// independent entries; the formal entry keeps its original thresholds.

import http from 'k6/http';
import { check } from 'k6';
import exec from 'k6/execution';
import { Counter, Rate } from 'k6/metrics';

export const iterationStarted = new Counter('payment_iteration_started');
export const businessOK = new Rate('payment_business_ok');
export const responseReceived = new Rate('payment_response_received');
export const businessFail = new Counter('payment_business_fail');
export const issues = new Counter('payment_issues');
export const timeout = new Counter('payment_timeout');
export const transport = new Counter('payment_transport_error');
export const status5xx = new Counter('payment_status_5xx');
export const status4xx = new Counter('payment_status_4xx');
export const statusOther = new Counter('payment_status_other');

export function createPaymentIteration({ baseUrl, apiKey, stage, orderPrefix }) {
  // Lightweight start counter at iteration entry. k6's built-in `iterations`
  // metric counts completed iterations, so this counter is the explicit start
  // count used by the formal runner.
  iterationStarted.add(1, { stage });
  const seq = exec.scenario.iterationInTest;
  if (typeof seq !== 'number' || seq < 0) {
    throw new Error('scenario.iterationInTest unavailable');
  }
  const orderNo = `${orderPrefix}${String(seq).padStart(8, '0')}`;
  const body = JSON.stringify({
    business_order_no: orderNo,
    amount: 100,
    currency: 'CNY',
  });
  const res = http.post(`${baseUrl}/api/v1/payments`, body, {
    headers: {
      'Authorization': `Bearer ${apiKey}`,
      'Content-Type': 'application/json',
      'Accept': 'application/json',
    },
    timeout: '2s',
    redirects: 0,
    throw: false,
    tags: { stage },
  });

  responseReceived.add(res.status !== 0 ? 1 : 0, { stage });
  if (res.status >= 500) status5xx.add(1, { stage });
  else if (res.status >= 400) status4xx.add(1, { stage });
  else if (res.status !== 0 && res.status !== 201) statusOther.add(1, { stage });

  let parsed = null;
  try {
    parsed = res.json();
  } catch (e) {
    parsed = null;
  }
  const payment = parsed && typeof parsed === 'object' ? parsed.payment : null;
  const hasIssues = !!(parsed && typeof parsed === 'object' &&
    Object.prototype.hasOwnProperty.call(parsed, 'issues'));
  const statusOK = res.status === 201;
  const resultOK = !!(payment && payment.result === 'SUCCEEDED');
  const moneyOK = !!(payment && payment.amount === 100 && payment.currency === 'CNY');
  const business = statusOK && resultOK && !hasIssues && moneyOK;

  if (res.status !== 0) {
    businessOK.add(business, { stage });
    if (!business) businessFail.add(1, { stage });
  }
  if (hasIssues) issues.add(1, { stage });
  const timeoutHit = res.error_code === 1050 ||
    (res.error && String(res.error).toLowerCase().includes('timeout'));
  const transportHit = !timeoutHit && !!res.error;
  if (timeoutHit) {
    timeout.add(1, { stage });
  } else if (transportHit) {
    transport.add(1, { stage, error_code: String(res.error_code || 'unknown') });
  }
  if (!business) {
    // Failure-only evidence; order IDs are not metric labels.
    const rid = parsed && parsed.request_id ? parsed.request_id : '';
    console.warn(
      `ANOMALY order=${orderNo} status=${res.status} ` +
      `result=${payment && payment.result ? payment.result : 'missing'} ` +
      `issues=${hasIssues} error_code=${res.error_code || 0} request_id=${rid}`,
    );
  }

  check(res, {
    'status is 201': (r) => r.status === 201,
    'payment.result is SUCCEEDED': () => resultOK,
    'no issues': () => !hasIssues,
    'amount is 100 CNY': () => moneyOK,
  }, { stage });

  // Structured return used by the stress entry's per-stage metrics. The formal
  // and smoke/trial entries ignore it, so their behavior is unchanged.
  return {
    order_no: orderNo,
    sequence: seq,
    status: res.status,
    response_received: res.status !== 0,
    business_ok: business,
    has_issues: hasIssues,
    payment_result: payment && payment.result ? payment.result : null,
    timeout: timeoutHit,
    transport_error: transportHit,
    status_5xx: res.status >= 500,
    status_4xx: res.status >= 400 && res.status < 500,
    status_other: res.status !== 0 && res.status !== 201 && !(res.status >= 400),
    request_id: parsed && parsed.request_id ? parsed.request_id : null,
    duration_ms: res.timings && typeof res.timings.duration === 'number'
      ? res.timings.duration
      : null,
  };
}

// Strict correctness gates for independent runs. These intentionally include
// HTTP, transport, timeout, business, and client-scheduling failures so even a
// single failed request or dropped arrival fails the run. A configured rate
// that the allocated VUs cannot sustain must not pass silently. The formal
// entry does not use this function and keeps its original thresholds unchanged.
export function strictCreatePaymentThresholds() {
  return {
    payment_business_ok: ['rate==1'],
    payment_response_received: ['rate>0'],
    payment_business_fail: ['count==0'],
    payment_issues: ['count==0'],
    payment_timeout: ['count==0'],
    payment_transport_error: ['count==0'],
    payment_status_5xx: ['count==0'],
    payment_status_4xx: ['count==0'],
    payment_status_other: ['count==0'],
    http_req_failed: ['rate==0'],
    checks: ['rate==1'],
    payment_iteration_started: ['count>0'],
    dropped_iterations: ['count==0'],
  };
}
