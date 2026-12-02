"""Browser regression: uv run --with playwright python tests/admin_ui/cookie_pool_layout.py [Chrome executable]."""

import sys
from pathlib import Path

from playwright.sync_api import sync_playwright

UI = Path(__file__).resolve().parents[2] / 'internal/app/admin_ui'
BASE = 'http://admin.test'
ACCOUNT = dict(status='enabled', health='ok', cookie_count=22, key_cookies=['SID', 'OSID'],
               has_1psidts=True, has_osid=True, last_ok_at=1796209075, fail_count=0)
accounts = [dict(ACCOUNT, id=1), dict(ACCOUNT, id=2)]
EDIT_LABEL = 'LongAccountLabelWithoutSpaces' * 5 + ' &quot; <example> "'
EDIT_NOTE = 'Edit note with &amp; <tags> and "quotes"'
usage = {'status': 'not_fetched'}
posts = []


def handle(route):
    url = route.request.url
    if url == BASE + '/admin/' or url == BASE + '/admin/chart.umd.min.js':
        route.fulfill(path=UI / ('index.html' if url.endswith('/') else 'chart.umd.min.js'))
    elif url == BASE + '/admin/api/cookies':
        route.fulfill(json={'items': accounts, 'enabled': len(accounts), 'total': len(accounts)})
    elif '/admin/api/cookies/' in url and url.endswith('/usage'):
        if route.request.method == 'POST':
            posts.append(url)
            route.fulfill(json={'status': 'unsupported', 'workspace': True, 'pools': []})
        else:
            route.fulfill(json=usage)
    elif url == BASE + '/':
        route.fulfill(json={'version': 'fixture', 'models': []})
    elif url.startswith(BASE + '/admin/api/'):
        route.fulfill(json={'items': []})
    else:
        route.fulfill(status=404, body='')


GEOMETRY = '''() => {
  const table = document.querySelector('main table');
  const clip = table.parentElement.getBoundingClientRect();
  const rows = [...table.tBodies[0].rows];
  const groups = rows.map(row => row.querySelector('.actions')).filter(Boolean);
  return {
    scroll: table.parentElement.scrollWidth - table.parentElement.clientWidth,
    pageOverflow: document.documentElement.scrollWidth - document.documentElement.clientWidth,
    gap: Math.round(table.closest('.panel').getBoundingClientRect().bottom - table.getBoundingClientRect().bottom),
    clipped: groups.flatMap(group => [...group.querySelectorAll('button')].filter(button => {
      const r = button.getBoundingClientRect(), cell = group.closest('td').getBoundingClientRect();
      return r.width <= 0 || r.x < clip.x - 1 || r.right > Math.min(clip.right, cell.right) + 1;
    })).length,
    buttons: groups.map(group => group.querySelectorAll('button').length),
    actionRows: groups.map(group => new Set([...group.querySelectorAll('button')].map(b => Math.round(b.getBoundingClientRect().top))).size),
    card: getComputedStyle(table).display === 'block',
  };
}'''


def open_cookies(page):
    url = BASE + '/admin/#cookies'
    if page.url == url:
        page.reload()
    else:
        page.goto(url)
    page.locator('main table tbody tr').first.wait_for()
    if accounts:
        page.wait_for_function("[...document.querySelectorAll('[data-usage-account]')].every(el => el.dataset.usageSeq && !el.hasAttribute('aria-busy'))")


def verify(page, width, lang, must_fit_short=True):
    page.set_viewport_size({'width': width, 'height': 785})
    m = page.evaluate(GEOMETRY)
    problems = []
    if m['scroll'] > 1 or m['pageOverflow'] > 1 or m['clipped']:
        problems.append('table or action buttons overflow')
    if m['buttons'] != [6] * len(accounts):
        problems.append('missing actions')
    if width >= 1280 and any(r > 2 for r in m['actionRows']):
        problems.append('actions take more than 2 rows on desktop')
    if must_fit_short and m['gap'] > 45:
        problems.append('short panel stretches below table')
    print(f'{lang} {width}px {m}', flush=True)
    return [f'{lang} {width}px: {p}' for p in problems]


with sync_playwright() as pw:
    options = {'executable_path': sys.argv[1]} if len(sys.argv) > 1 else {}
    browser = pw.chromium.launch(**options)
    page = browser.new_page(viewport={'width': 1408, 'height': 785})
    errors = []
    page.on('pageerror', lambda err: errors.append(str(err)))
    page.route('**/*', handle)
    open_cookies(page)
    findings = verify(page, 1408, 'zh')
    accounts[:] = [dict(ACCOUNT, id=1, label=EDIT_LABEL, note=EDIT_NOTE, authuser=2,
                        health='dead', fail_count=4, last_error='long-upstream-error-' * 25,
                        has_1psidts=False, has_osid=False), dict(ACCOUNT, id=2)]
    usage = {'status': 'ok', 'subscription_tier': 'TIER1', 'fetched_at': 1796209075,
             'pools': [{'pool_type': 'GXU_FIVE_HOURLY', 'used_percent': 50, 'reset_at': 4102444800},
                       {'pool_type': 'GXU_WEEKLY', 'used_percent': 90, 'reset_at': 4102444800}]}
    for lang in ('zh', 'en'):
        page.evaluate('(lang) => localStorage.setItem("lang", lang)', lang)
        open_cookies(page)
        for width in (320, 390, 768, 900, 950, 1024, 1280, 1408, 1920):
            findings += verify(page, width, lang)
    page.set_viewport_size({'width': 390, 'height': 785})
    page.wait_for_function("document.querySelector('td.account-usage').dataset.label === 'Official usage / reset'")
    assert page.locator('tbody tr').last.get_by_text('Failed 0', exact=True).is_visible()
    assert page.get_by_text('#2 · SAPISID —', exact=True).is_visible()
    page.get_by_role('button', name='Edit', exact=True).first.click()
    label_field = page.locator('.modal [data-name="label"]')
    label_field.wait_for(timeout=3000)
    assert label_field.input_value() == EDIT_LABEL
    assert page.locator('.modal [data-name="note"]').input_value() == EDIT_NOTE
    page.keyboard.press('Escape')
    page.locator('.modal').wait_for(state='hidden')
    page.get_by_role('button', name='Usage', exact=True).first.click()
    page.locator('[data-usage-account="1"]').get_by_text('Workspace', exact=True).wait_for()
    assert posts == [BASE + '/admin/api/cookies/1/usage'], posts
    page.get_by_role('button', name='中', exact=True).click()
    page.wait_for_function("document.documentElement.lang === 'zh-CN' && document.querySelector('td.account-usage').dataset.label === '官方用量 / 重置时间'")
    page.locator('summary', has_text='最近错误').click()
    assert 'long-upstream-error-' in page.locator('details[open]').inner_text()
    findings += verify(page, 390, 'expanded error')
    page.set_viewport_size({'width': 1024, 'height': 785})
    assert page.evaluate(GEOMETRY)['card']
    page.locator('[onclick="toggleSidebar()"]').click()
    page.wait_for_function("getComputedStyle(document.querySelector('main table')).display === 'table'")
    findings += verify(page, 1024, 'collapsed sidebar')
    accounts.clear()
    open_cookies(page)
    findings += verify(page, 390, 'empty')
    browser.close()
    assert not errors, errors
    assert not findings, '\n'.join(findings)
