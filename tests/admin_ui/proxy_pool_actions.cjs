const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const html = fs.readFileSync(path.join(__dirname, '../../internal/app/admin_ui/index.html'), 'utf8');
const script = html.match(/<script>([\s\S]*?)<\/script>/)[1];
// Evaluate the panel script without making the unrelated boot request.
const boot = script.indexOf('// boot — try fetching stats');
assert.ok(boot > 0);

function fixture(respond, lang = 'zh', timers = { setTimeout, clearTimeout }) {
  const requests = [];
  const elements = Object.fromEntries(
    ['proxyImportResult', 'proxyCheckProgress', 'proxyCheckSelected', 'proxyCheckAll', 'proxySelectAll']
      .map(id => [id, {}]),
  );
  const rows = new Map();
  function mount(ids) {
    rows.clear();
    for (const id of ids) {
      const checkbox = { dataset: { proxySelect: String(id) }, setAttribute() {} };
      const result = {};
      const button = {};
      rows.set(id, { checkbox, result, button });
    }
  }
  const root = {
    querySelector(selector) {
      const match = selector.match(/^\[data-proxy-result="(\d+)"\]$/);
      return match ? rows.get(Number(match[1]))?.result : elements[selector.slice(1)];
    },
    querySelectorAll(selector) {
      const key = { '[data-proxy-select]': 'checkbox', '[data-proxy-check]': 'button' }[selector];
      assert.ok(key, selector);
      return [...rows.values()].map(row => row[key]);
    },
  };
  const main = {
    classList: { toggle() {} },
    set innerHTML(markup) {
      mount(Array.from(markup.matchAll(/data-proxy-select="(\d+)"/g), match => Number(match[1])));
    },
  };
  const context = vm.createContext({
    AbortController,
    TextEncoder,
    ...timers,
    location: { hash: '#proxies' },
    history: { replaceState() {} },
    localStorage: { getItem: () => lang },
    document: {
      getElementById: id => ({ proxyPool: root, main })[id],
      querySelectorAll: () => [],
    },
    async fetch(url, options) {
      requests.push({ url, options });
      const { status = 200, body, json = async () => body } = await respond(url, options);
      return { status, ok: status >= 200 && status < 300, json };
    },
  });
  vm.runInContext(script.slice(0, boot) + '\n;currentPage = "proxies";', context);
  return { context, requests, elements, rows, mount, run: code => vm.runInContext(code, context) };
}

test('exit IP and latency survive rerender, with a separate echo failure warning', async () => {
  let echo = true;
  const app = fixture(url => ({body: {id:1,ok:true,latency_ms:123,...(echo ? {exit_ip:'8.8.4.4'} : {exit_ip_error:'出口 IP 获取失败'})}}));
  app.mount([1]);
  await app.run('checkProxies([1])');
  assert.match(app.rows.get(1).result.textContent,/123ms/);
  assert.match(app.rows.get(1).result.textContent,/8\.8\.4\.4/);
  app.mount([1]);app.run('renderProxyPoolActions()');
  assert.match(app.rows.get(1).result.textContent,/8\.8\.4\.4/);
  echo=false;await app.run('checkProxies([1])');
  assert.match(app.rows.get(1).result.textContent,/123ms/);
  assert.match(app.rows.get(1).result.textContent,/出口 IP 获取失败/);
  assert.equal(app.run('proxyCheckRun.passed'),1);
});

function manualTimers() {
  const scheduled = new Map();
  let now = 0;
  return {
    scheduled,
    globals: {
      setTimeout(callback, delay) {
        const timer = Symbol('timer');
        scheduled.set(timer, { callback, at: now + delay });
        return timer;
      },
      clearTimeout(timer) { scheduled.delete(timer); },
    },
    advance(ms) {
      now += ms;
      for (const { callback, at } of scheduled.values()) {
        if (at <= now) callback();
      }
    },
  };
}

test('batch append sends exact text and renders an escaped, credential-free summary', async () => {
  const name = '<img onerror=alert(1)> https://fixture-user:fixture-pass@proxy.invalid';
  const app = fixture(() => ({
    body: {
      added: 1, skipped: 1, failed: 1,
      items: [
        { line: 1, status: 'added', name },
        { line: 3, status: 'skipped' },
        { line: 4, status: 'failed', error: '<svg onload=alert(1)> fixture-secret' },
      ],
    },
  }), 'en');
  const text = '  http://proxy.invalid:8080#sample\n\ninvalid  ';
  app.context.input = text;
  app.run(`buildModal = async options => {
    if (!options.bodyHTML.includes('<textarea')) throw new Error('missing textarea');
    return options.onSubmit({ querySelector: () => ({ value: input }) });
  };
  let refreshes = 0;
  refreshPage = async () => { refreshes++; };`);
  await app.run('importProxies()');
  assert.equal(app.requests.length, 1);
  const [{ url, options }] = app.requests;
  assert.equal(url, 'api/proxies/import');
  assert.equal(options.method, 'POST');
  assert.equal(options.headers['X-Requested-With'], 'XMLHttpRequest');
  assert.equal(options.headers['Content-Type'], 'application/json');
  assert.deepEqual(JSON.parse(options.body), { text });
  assert.equal(app.run('refreshes'), 1);
  const result = app.elements.proxyImportResult.innerHTML;
  assert.match(result, /Added 1 · Skipped 1 · Failed 1/);
  assert.match(result, /Line 1.*&lt;img onerror=alert\(1\)&gt;/);
  assert.match(result, /Line 3.*Skipped/);
  assert.match(result, /Line 4.*Failed/);
  assert.doesNotMatch(result, /<img|<svg|fixture-(user|pass|secret)|https:\/\//);
});

test('invalid input stays in the modal and an HTTP 400 never refreshes the pool', async () => {
  const app = fixture(() => ({ status: 400, body: { error: 'fixture-secret' } }));
  app.run(`let modalError;
  buildModal = async options => {
    const submit = value => options.onSubmit({ querySelector: () => ({ value }) });
    for (const input of ['  ', 'one\\n'.repeat(201), '测'.repeat(350000)]) {
      if (!(await submit(input)).error) throw new Error('input should be rejected');
    }
    modalError = (await submit('invalid')).error;
    return null;
  };
  refreshPage = () => { throw new Error('unexpected refresh'); };`);
  await app.run('importProxies()');
  assert.equal(app.requests.length, 1);
  assert.ok(app.run('modalError'));
  assert.doesNotMatch(app.run('modalError'), /fixture-secret/);
});

test('import measures the exact UTF-8 JSON body, including escapes and envelope', async () => {
  const base = 'http://proxy.invalid:8080#样本"\\';
  const limit = 1024 * 1024;
  const remaining = limit - Buffer.byteLength(JSON.stringify({ text: base }));
  const text = base + '\n'.repeat(Math.floor(remaining / 2)) + ' '.repeat(remaining % 2);
  const oversized = text + ' ';
  assert.equal(Buffer.byteLength(JSON.stringify({ text })), limit);
  assert.equal(Buffer.byteLength(JSON.stringify({ text: oversized })), limit + 1);
  assert.ok(Buffer.byteLength(oversized) < limit);

  const app = fixture(() => ({ body: { added: 1, skipped: 0, failed: 0, items: [] } }));
  app.context.text = text;
  app.context.oversized = oversized;
  app.run(`let oversizedError, accepted;
  buildModal = async options => {
    const submit = value => options.onSubmit({ querySelector: () => ({ value }) });
    oversizedError = (await submit(oversized)).error;
    accepted = await submit(text);
  };
  refreshPage = async () => {};`);
  await app.run('importProxies()');
  assert.ok(app.run('oversizedError'));
  assert.equal(app.run('accepted'), true);
  assert.equal(app.requests.length, 1);
  assert.equal(app.requests[0].options.body, JSON.stringify({ text }));
});

test('row, selected and all checks use visible IDs, including disabled proxies', async () => {
  const app = fixture(url => {
    if (url === 'api/proxies') return { body: { items: [
      { id: 1, enabled: true }, { id: 2, enabled: false }, { id: 3, enabled: true },
    ] } };
    if (url === 'api/proxy-sources') return { body: { items: [] } };
    const id = Number(url.split('/')[2]);
    return { body: { id, ok: true, latency_ms: id * 10 } };
  });
  const markup = await app.run('pages.proxies()');
  assert.match(markup, /importProxies\(\)/);
  assert.match(markup, /checkProxies\(\[2\]\)/);
  assert.match(markup, /data-proxy-select="2"(?![^>]*disabled)/);
  assert.match(markup, /checkSelectedProxies\(\)/);
  assert.match(markup, /checkAllProxies\(\)/);
  app.requests.length = 0;
  app.mount([1, 2, 3]);
  await app.run('checkProxies([2])');
  app.run('selectProxy(1, true); selectProxy(3, true);');
  assert.equal(app.elements.proxySelectAll.indeterminate, true);
  await app.run('checkSelectedProxies()');
  assert.equal(app.rows.get(1).checkbox.checked, true);
  assert.equal(app.rows.get(2).checkbox.checked, false);
  app.run('selectAllProxies(true)');
  assert.equal(app.elements.proxySelectAll.checked, true);
  app.run('selectAllProxies(false)');
  assert.equal(app.elements.proxyCheckSelected.disabled, true);
  await app.run('checkAllProxies()');
  assert.deepEqual(app.requests.map(({ url }) => url), [2, 1, 3, 1, 2, 3].map(id => `api/proxies/${id}/check`));
  for (const { options } of app.requests) {
    assert.equal(options.method, 'POST');
    assert.equal(options.headers['X-Requested-With'], 'XMLHttpRequest');
    assert.equal(options.body, undefined);
  }
  assert.match(app.rows.get(2).result.textContent, /20ms/);
});

test('checks snapshot targets, cap concurrency and count every failure across page changes', async () => {
  const pending = new Map();
  let maxActive = 0;
  const app = fixture(url => {
    if (url === 'api/proxies') return { body: { items: [1, 3, 4, 5, 6, 9].map(id => ({ id })) } };
    if (url === 'api/proxy-sources') return { body: { items: [] } };
    return new Promise((resolve, reject) => {
      const id = Number(url.split('/')[2]);
      pending.set(id, result => {
        pending.delete(id);
        if (result instanceof Error) reject(result);
        else resolve(result);
      });
      maxActive = Math.max(maxActive, pending.size);
    });
  }, 'en');
  app.mount([1, 2, 3, 4, 5, 6]);
  app.run('pages.other = async () => "Other page"; selectProxy(1, true);');
  const run = app.run('checkAllProxies()');
  assert.equal(pending.size, 4);
  assert.equal(app.elements.proxyCheckAll.disabled, true);
  await app.run('checkProxies([1]); checkSelectedProxies(); checkAllProxies()');
  assert.equal(app.requests.length, 4);
  pending.get(1)({ body: { id: 1, ok: true, latency_ms: 14 } });
  await new Promise(setImmediate);
  assert.match(app.elements.proxyCheckProgress.textContent, /1\/6.*Passed 1.*Failed 0/);
  const oldRow = app.rows.get(2).result;
  await app.run('switchPage("other")');
  pending.get(2)({ status: 404, body: { error: 'missing fixture-secret' } });
  await new Promise(setImmediate);
  assert.doesNotMatch(oldRow.textContent || '', /missing/i);
  await app.run('switchPage("proxies")');
  await app.run('refreshPage()');
  assert.equal(app.rows.get(1).checkbox.checked, true);
  assert.match(app.rows.get(1).result.textContent, /14ms/);
  assert.doesNotMatch(app.rows.get(9).result.textContent, /14ms/);
  pending.get(3)({ status: 429, body: { error: 'busy fixture-secret' } });
  pending.get(4)(new Error('network fixture-secret'));
  pending.get(5)({ body: { id: 5, ok: false, error: 'TLS fixture-secret' } });
  pending.get(6)({ body: { id: 6, ok: true, latency_ms: 70 } });
  await run;
  assert.equal(maxActive, 4);
  assert.deepEqual(app.requests.filter(({ options }) => options.method).map(({ url }) => url),
    [1, 2, 3, 4, 5, 6].map(id => `api/proxies/${id}/check`));
  assert.deepEqual(app.requests.filter(({ options }) => !options.method).map(({ url }) => url),
    ['api/proxies', 'api/proxy-sources', 'api/proxies', 'api/proxy-sources']);
  assert.match(app.elements.proxyCheckProgress.textContent, /6\/6.*Passed 2.*Failed 4/);
  assert.match(app.rows.get(3).result.textContent, /429/);
  assert.match(app.rows.get(4).result.textContent, /Network error/i);
  assert.match(app.rows.get(5).result.textContent, /Handshake failed/i);
  assert.equal(app.elements.proxyCheckAll.disabled, false);
  app.mount([2, 6]);
  app.run('renderProxyPoolActions()');
  assert.match(app.rows.get(2).result.textContent, /missing/i);
  assert.match(app.rows.get(6).result.textContent, /70ms/);
  for (const { result } of app.rows.values()) assert.doesNotMatch(result.textContent, /fixture-secret/);
});

for (const phase of ['headers', 'JSON body']) {
  test(`a stalled ${phase} times out under the original request deadline`, async () => {
    const timers = manualTimers();
    let sendHeaders, sendBody;
    let jsonReads = 0;
    const app = fixture(() => new Promise(resolve => { sendHeaders = resolve; }), 'en', timers.globals);
    const response = {
      json() {
        jsonReads++;
        return new Promise(resolve => { sendBody = resolve; });
      },
    };
    app.mount([1]);
    app.run('selectProxy(1, true)');
    const run = app.run('checkAllProxies()');
    const [{ options }] = app.requests;
    assert.ok(options.signal instanceof AbortSignal);
    assert.equal(options.signal.aborted, false);
    assert.equal(timers.scheduled.size, 1);
    const [{ at }] = timers.scheduled.values();
    assert.ok(at > 1 && at <= 15_000);
    timers.advance(at - 1);
    if (phase === 'JSON body') {
      sendHeaders(response);
      await new Promise(setImmediate);
      assert.equal(jsonReads, 1);
      assert.equal(timers.scheduled.size, 1);
      assert.equal([...timers.scheduled.values()][0].at, at);
    }
    assert.equal(options.signal.aborted, false);
    assert.equal(app.elements.proxyCheckAll.disabled, true);
    timers.advance(1);
    await run;
    assert.equal(options.signal.aborted, true);
    assert.equal(timers.scheduled.size, 0);
    assert.match(app.rows.get(1).result.textContent, /timed out/i);
    assert.match(app.elements.proxyCheckProgress.textContent, /1\/1.*Passed 0.*Failed 1/);
    assert.equal(app.elements.proxyCheckAll.disabled, false);
    assert.equal(app.elements.proxyCheckSelected.disabled, false);
    assert.equal(app.rows.get(1).button.disabled, false);
    if (phase === 'headers') sendHeaders(response);
    else sendBody({ id: 1, ok: true, latency_ms: 12 });
    await new Promise(setImmediate);
    assert.equal(jsonReads, phase === 'headers' ? 0 : 1);
    assert.match(app.rows.get(1).result.textContent, /timed out/i);
  });
}

test('staggered unauthorized responses open login once and cancel queued checks', async () => {
  const pending = new Map();
  const timers = manualTimers();
  const app = fixture(url => new Promise(resolve => {
    pending.set(Number(url.split('/')[2]), resolve);
  }), 'en', timers.globals);
  app.mount([1, 2, 3, 4, 5, 6]);
  app.run(`let loginRenders = 0, tokenInput;
  renderLogin = () => { loginRenders++; tokenInput = { value: '' }; };`);
  const run = app.run('checkAllProxies()');
  assert.deepEqual([...pending.keys()], [1, 2, 3, 4]);
  pending.get(1)({ status: 401 });
  await new Promise(setImmediate);
  assert.equal(app.run('loginRenders'), 1);
  app.run('tokenInput.value = "partial"');
  assert.deepEqual([...pending.keys()], [1, 2, 3, 4]);
  assert.match(app.elements.proxyCheckProgress.textContent, /3\/6.*Passed 0.*Failed 1.*Canceled 2/);
  assert.equal(app.elements.proxyCheckAll.disabled, true);
  assert.ok(app.requests.every(({ options }) => !options.signal.aborted));
  pending.get(2)({ status: 401 });
  await new Promise(setImmediate);
  assert.equal(app.run('loginRenders'), 1);
  assert.equal(app.run('tokenInput.value'), 'partial');
  pending.get(3)({ body: { id: 3, ok: true, latency_ms: 14 } });
  pending.get(4)({ status: 404 });
  await run;
  assert.deepEqual([...pending.keys()], [1, 2, 3, 4]);
  assert.match(app.rows.get(3).result.textContent, /14ms/);
  assert.match(app.rows.get(5).result.textContent, /canceled/i);
  assert.match(app.rows.get(6).result.textContent, /canceled/i);
  assert.match(app.elements.proxyCheckProgress.textContent, /6\/6.*Passed 1.*Failed 3.*Canceled 2/);
  assert.equal(app.elements.proxyCheckAll.disabled, false);
  assert.equal(timers.scheduled.size, 0);
});

test('health results translate only known server errors', async () => {
  const messages = ['测活超时', '测活已取消', '隧道连接或 TLS 握手失败（不是 Cookie 错误）', 'fixture-secret'];
  for (const [lang, expected] of [
    ['zh', [...messages.slice(0, 3), '隧道或 TLS 握手失败']],
    ['en', ['Health check timed out', 'Health check canceled',
      'Tunnel connection or TLS handshake failed (unrelated to cookies)', 'Tunnel or TLS handshake failed']],
  ]) {
    const app = fixture(url => {
      const id = Number(url.split('/')[2]);
      return { body: { id, ok: false, error: messages[id - 1] } };
    }, lang);
    app.mount([1, 2, 3, 4]);
    await app.run('checkAllProxies()');
    assert.deepEqual([...app.rows.values()].map(({ result }) => result.textContent), expected);
  }
});

test('standard proxy URL cells strip the fragment from both the text and tooltip', async () => {
  const schemes = ['http', 'https', 'socks5'];
  const app = fixture(url => ({ body: { items: url === 'api/proxies' ? schemes.map((scheme, index) => ({
    id: index + 1,
    name: 'Imported proxy',
    url: `${scheme}://user:fixture-auth@proxy.invalid:8080#https://u:fixture-remark@remark.invalid`,
  })) : [] } }));
  const markup = await app.run('pages.proxies()');
  const cells = [...markup.matchAll(/<span class="pre proxy-url" title="([^"]*)">([^<]*)<\/span>/g)]
    .filter(([, title]) => title.includes('proxy.invalid'));
  assert.deepEqual(cells.map(([, title, value]) => [title === value, title.split(':')[0]]),
    schemes.map(scheme => [true, scheme]));
  for (const [, title, value] of cells) {
    assert.ok(title === `${title.split(':')[0]}://user:***@proxy.invalid:8080`, 'Tooltip contains more than the masked proxy URL');
    assert.ok(value === title, 'Displayed URL differs from the masked tooltip');
  }
});

function captureImportModal(app, text) {
  const textarea = { value: text };
  const submit = { disabled: false };
  const cancel = { disabled: false };
  app.context.importOverlay = {
    isConnected: true,
    querySelector: selector => ({
      textarea, '[data-act=ok]': submit, '[data-act=cancel]': cancel,
    })[selector],
  };
  app.run(`let submitImport, modalOpens = 0;
    buildModal = async options => {
      modalOpens++;
      submitImport = () => options.onSubmit(importOverlay);
    };`);
  return { textarea, submit, cancel };
}

for (const phase of ['headers', 'JSON body']) {
  test(`batch append times out while awaiting ${phase}, keeping the input and allowing further use`, async () => {
    const timers = manualTimers();
    let sendHeaders, sendBody;
    let jsonReads = 0;
    const app = fixture(() => new Promise(resolve => { sendHeaders = resolve; }), 'en', timers.globals);
    const response = {
      json() {
        jsonReads++;
        return new Promise(resolve => { sendBody = resolve; });
      },
    };
    const input = '  http://proxy.invalid:8080#sample\n\n  ';
    const { textarea, submit, cancel } = captureImportModal(app, input);
    app.run('let refreshes = 0; refreshPage = () => { refreshes++; };');
    await app.run('importProxies()');
    const run = app.run('submitImport()');
    const [{ options }] = app.requests;
    assert.equal(app.run('proxyImportPending'), true);
    assert.equal(submit.disabled, true);
    assert.ok(options.signal instanceof AbortSignal);
    assert.deepEqual([...timers.scheduled.values()].map(({ at }) => at), [30_000]);
    await app.run('importProxies()');
    assert.equal(app.run('modalOpens'), 1);
    assert.equal(await app.run('submitImport()'), false);

    timers.advance(29_999);
    if (phase === 'JSON body') {
      sendHeaders(response);
      await new Promise(setImmediate);
      assert.equal(jsonReads, 1);
      assert.deepEqual([...timers.scheduled.values()].map(({ at }) => at), [30_000]);
    }
    assert.equal(options.signal.aborted, false);
    assert.equal(app.run('proxyImportPending'), true);
    timers.advance(1);
    app.context.importOutcome = await run;
    assert.match(app.run('t(importOutcome.error)'), /timed out.*(?:unconfirmed|could not be confirmed)/i);
    assert.equal(options.signal.aborted, true);
    assert.equal(timers.scheduled.size, 0);
    assert.equal(app.run('proxyImportPending'), false);
    assert.equal(submit.disabled, false);
    assert.equal(cancel.disabled, false);
    assert.equal(textarea.value, input);

    if (phase === 'headers') sendHeaders(response);
    else sendBody({ added: 1, skipped: 0, failed: 0, items: [] });
    await new Promise(setImmediate);
    assert.equal(jsonReads, phase === 'headers' ? 0 : 1);
    assert.equal(app.run('proxyImportResult'), null);
    assert.equal(app.run('refreshes'), 0);
    assert.equal(app.requests.length, 1);
  });
}

test('confirmed append settles before the refresh and a refresh rejection never repeats the POST', async () => {
  const timers = manualTimers();
  const app = fixture(() => ({
    body: { added: 1, skipped: 0, failed: 0, items: [] },
  }), 'en', timers.globals);
  const { submit } = captureImportModal(app, 'http://proxy.invalid:8080');
  let failRefresh;
  app.context.stalledRefresh = new Promise((resolve, reject) => { failRefresh = reject; });
  app.run(`let refreshes = 0, pendingAtRefresh;
    refreshPage = () => {
      refreshes++;
      pendingAtRefresh = proxyImportPending;
      return stalledRefresh;
    };`);
  await app.run('importProxies()');
  const run = app.run('submitImport()');
  await new Promise(setImmediate);
  assert.equal(app.run('refreshes'), 1);
  assert.equal(app.run('pendingAtRefresh'), false);
  assert.equal(await run, true);
  assert.equal(submit.disabled, false);
  assert.match(app.elements.proxyImportResult.innerHTML, /Added 1/);
  failRefresh(new Error('refresh failed'));
  await new Promise(setImmediate);
  assert.equal(app.run('proxyImportPending'), false);
  assert.equal(timers.scheduled.size, 0);
  assert.equal(app.requests.length, 1);
});

test('per-line failures show only allowlisted validation messages in both languages', async () => {
  const messages = [
    '代理链接过长',
    '代理链接无效，请检查协议、端口及分享参数',
    '代理地址无效',
    '代理地址需要有效的 host:port',
  ];
  const english = [
    'Proxy link is too long',
    'Invalid proxy link. Check the protocol, port, and share parameters',
    'Invalid proxy address',
    'Proxy address requires a valid host:port',
  ];
  for (const [lang, expected] of [['zh', messages], ['en', english]]) {
    const errors = [...messages, messages[0] + ' <b>fixture-secret</b>', '__proto__'];
    const app = fixture(() => ({ body: {
      added: 0, skipped: 0, failed: errors.length,
      items: errors.map((error, index) => ({ line: index + 1, status: 'failed', error })),
    } }), lang);
    captureImportModal(app, 'invalid');
    app.run('refreshPage = async () => {};');
    await app.run('importProxies()');
    assert.equal(await app.run('submitImport()'), true);
    const result = app.elements.proxyImportResult.innerHTML;
    const rows = [...result.matchAll(/<li>(.*?)<\/li>/g)].map(([, row]) => row);
    const [line, failed] = lang === 'zh' ? ['输入行', '失败'] : ['Line', 'Failed'];
    assert.deepEqual(rows, errors.map((_, index) =>
      `${line} ${index + 1} · ${failed}${expected[index] ? ' · ' + expected[index] : ''}`));
  }
});
