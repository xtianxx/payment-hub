// Formal create-payment benchmark entry.
//
// This file remains the compatibility entry used by run_payment_create.py.
// Its scenarios, metric names, thresholds, summary JSON path, order numbering,
// and tags must not change here. The shared request/check implementation lives
// in ./k6/flows/create-payment.js so independent smoke/trial entries can reuse
// it without altering the formal protocol.

import {
  requireApiKey,
  requireLoopbackBaseUrl,
  requireOrderPrefix,
  requireStage,
} from './k6/lib/config.js';
import { createPaymentIteration } from './k6/flows/create-payment.js';

const STAGE = __ENV.STAGE || 'smoke';
const RATE = Number(__ENV.RATE || '2');
const DURATION = __ENV.DURATION || '5s';
const EXECUTOR = __ENV.EXECUTOR || 'constant-arrival-rate';
const START_RATE = Number(__ENV.START_RATE || '0');
const BASE_URL = __ENV.BASE_URL || '';
const API_KEY = __ENV.PERF_API_KEY || '';
const ORDER_PREFIX = __ENV.ORDER_PREFIX || '';
const PRE_VUS = Number(__ENV.PRE_VUS || '4');
const MAX_VUS = Number(__ENV.MAX_VUS || '8');
const SUMMARY_PATH = __ENV.SUMMARY_PATH || 'payment-create-summary.json';

const scenario = EXECUTOR === 'ramping-arrival-rate'
  ? {
      executor: 'ramping-arrival-rate',
      startRate: START_RATE,
      timeUnit: '1s',
      stages: [{ target: RATE, duration: DURATION }],
      preAllocatedVUs: PRE_VUS,
      maxVUs: MAX_VUS,
      gracefulStop: '10s',
    }
  : {
      executor: 'constant-arrival-rate',
      rate: RATE,
      timeUnit: '1s',
      duration: DURATION,
      preAllocatedVUs: PRE_VUS,
      maxVUs: MAX_VUS,
      gracefulStop: '10s',
    };

export const options = {
  scenarios: {
    [STAGE]: scenario,
  },
  // Correctness guard only, not an SLO. Transport coverage is separate.
  thresholds: {
    payment_business_ok: ['rate==1'],
    payment_response_received: ['rate>0'],
  },
  noConnectionReuse: false,
  summaryTrendStats: ['avg', 'min', 'med', 'p(90)', 'p(95)', 'p(99)', 'max'],
};

export function setup() {
  requireLoopbackBaseUrl(BASE_URL);
  requireApiKey(API_KEY);
  requireOrderPrefix(ORDER_PREFIX, 'ORDER_PREFIX');
  requireStage(STAGE, 'STAGE');
  if (EXECUTOR === 'ramping-arrival-rate') {
    if (!(START_RATE >= 0 && START_RATE <= 400)) {
      throw new Error('START_RATE must be in [0, 400]');
    }
    if (!(RATE >= 0 && RATE <= 400)) {
      throw new Error('RATE must be in [0, 400] for ramping stages');
    }
    if (START_RATE === RATE) {
      throw new Error('ramping stage requires START_RATE != RATE');
    }
  } else if (EXECUTOR === 'constant-arrival-rate') {
    if (!(RATE > 0 && RATE <= 400)) {
      throw new Error('RATE must be in (0, 400]');
    }
  } else {
    throw new Error('EXECUTOR must be constant-arrival-rate or ramping-arrival-rate');
  }
  if (!(PRE_VUS > 0 && MAX_VUS >= PRE_VUS && MAX_VUS <= 128)) {
    throw new Error('VUs must satisfy 0 < PRE_VUS <= MAX_VUS <= 128');
  }
  console.log(
    `stage=${STAGE} executor=${EXECUTOR} start=${START_RATE}/s rate=${RATE}/s ` +
    `duration=${DURATION} maxVUs=${MAX_VUS} prefix=${ORDER_PREFIX}`,
  );
}

export default function () {
  createPaymentIteration({
    baseUrl: BASE_URL,
    apiKey: API_KEY,
    stage: STAGE,
    orderPrefix: ORDER_PREFIX,
  });
}

export function handleSummary(data) {
  return {
    [SUMMARY_PATH]: JSON.stringify(data, null, 2) + '\n',
  };
}
