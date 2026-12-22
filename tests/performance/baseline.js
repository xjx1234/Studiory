// 仅由 scripts/perf-baseline.sh 对隔离的本地实例执行。不使用外部 JS 模块。
import http from 'k6/http';
import { check, fail } from 'k6';
import { Counter, Trend } from 'k6/metrics';

const base = __ENV.PERF_BASE;
const scenario = __ENV.PERF_CASE;
if (!/^http:\/\/127\.0\.0\.1:\d+$/.test(base) || !__ENV.PERF_PASSWORD) {
  throw new Error('Use make perf-baseline with an isolated local server');
}
const names = {
  login: ['login'], refresh: ['refresh'], profile: ['profile'],
  todo: ['create', 'read', 'update', 'delete'], admin: ['admin'],
  outage: ['health', 'ready'], recovered: ['profile'],
}[scenario];
if (!names) throw new Error('Unknown PERF_CASE');
const trends = {};
const failures = new Counter('business_errors');
const thresholds = { checks: ['rate==1'], business_errors: ['count==0'] };
for (const name of names) {
  trends[name] = new Trend(`api_${name}`, true);
}
export const options = {
  scenarios: { baseline: {
    executor: 'constant-vus', vus: Number(__ENV.PERF_VUS), duration: `${__ENV.PERF_SECONDS}s`, gracefulStop: '10s',
  } },
  maxRedirects: 0, summaryTrendStats: ['count', 'avg', 'p(95)', 'p(99)'], thresholds,
  // 避免动态 Todo ID 产生大量 URL 标签。
  systemTags: ['name', 'method', 'status', 'scenario', 'expected_response'],
};

// k6 每个 VU 拥有独立 JS 状态；刷新令牌只能被当前 VU 串行消费一次。
let session;
function call(name, method, path, payload, valid, expected = 200) {
  const headers = { 'Content-Type': 'application/json' };
  if (session && !path.startsWith('/api/v1/auth/')) headers.Authorization = `Bearer ${session.access_token}`;
  const res = http.request(method, base + path, payload ? JSON.stringify(payload) : null, {
    headers, tags: { name }, timeout: '8s', responseCallback: http.expectedStatuses(expected),
  });
  let body;
  try { body = res.json(); } catch (_) { body = null; }
  const ok = check(res, { [name]: () => res.status === expected && body !== null &&
    body.code === (expected === 503 ? 50002 : 0) && valid(body.data) });
  failures.add(ok ? 0 : 1);
  if (trends[name]) trends[name].add(res.timings.duration);
  if (!ok) fail(`${name}: HTTP ${res.status}, code=${body?.code}`);
  return body.data;
}

const tokenPair = (pair) => !!(pair?.access_token && pair?.refresh_token);
export default function () {
  if (scenario === 'outage') {
    call('health', 'GET', '/health', null, (d) => d?.status === 'ok');
    call('ready', 'GET', '/ready', null, (d) => d?.status === 'unready' &&
      d.checks.some((c) => c.name === 'Redis' && !c.ok) && d.checks.some((c) => c.name === 'postgres' && c.ok), 503);
    return;
  }
  const email = scenario === 'admin' ? 'admin@baseline.test' : `vu${__VU}@baseline.test`;
  if (!session || scenario === 'login') {
    session = call('login', 'POST', '/api/v1/auth/login', {
      grant_type: 'password', email, password: __ENV.PERF_PASSWORD,
    }, (d) => tokenPair(d?.tokens) && d.user?.role === (scenario === 'admin' ? 'admin' : 'user')).tokens;
  }
  if (scenario === 'refresh') {
    const previous = session.refresh_token;
    session = null; // 失败后下一次迭代重新登录，不重用结果未知的旧票。
    session = call('refresh', 'POST', '/api/v1/auth/refresh', { refresh_token: previous },
      (d) => tokenPair(d) && d.refresh_token !== previous);
  } else if (scenario === 'profile' || scenario === 'recovered') {
    call('profile', 'GET', '/api/v1/user/profile', null, (d) => d?.email === email);
  } else if (scenario === 'admin') {
    call('admin', 'GET', '/api/v1/admin/users?page=1&page_size=20&keyword=fixture-', null,
      (d) => d?.total === Number(__ENV.PERF_ROWS) && d.items?.length === 20);
  } else if (scenario === 'todo') {
    const title = `baseline-${__VU}-${__ITER}`;
    const created = call('create', 'POST', '/api/v1/user/todos', { title }, (d) => d?.id && d.title === title);
    const path = `/api/v1/user/todos/${created.id}`;
    try {
      call('read', 'GET', path, null, (d) => d?.id === created.id && d.title === title);
      call('update', 'PATCH', path, { done: true }, (d) => d?.done === true && d.title === title);
    } finally {
      call('delete', 'DELETE', path, null, (d) => d === null);
    }
  }
}

export function handleSummary(data) {
  const seconds = data.state.testRunDurationMs / 1000;
  const endpoints = names.map((name) => {
    const m = data.metrics[`api_${name}`]?.values || {};
    return { name, samples: m.count, rps: m.count / seconds, avg_ms: m.avg,
      p95_ms: m['p(95)'], p99_ms: m['p(99)'] };
  });
  // 只输出聚合数据，不保存响应、令牌、请求头或账号密码。
  const report = { scenario, seconds, endpoints, errors: data.metrics.business_errors?.values.count,
    checks: data.metrics.checks?.values };
  return { [__ENV.PERF_REPORT]: JSON.stringify(report, null, 2) + '\n' };
}
