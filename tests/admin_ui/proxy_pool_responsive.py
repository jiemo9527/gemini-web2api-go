"""Offline real-browser proxy workbench regression; all network intercepted."""
import sys,json,os
from pathlib import Path
from playwright.sync_api import sync_playwright
UI=Path(__file__).resolve().parents[2]/'internal/app/admin_ui'
BASE='http://admin.test'
proxies=[dict(id=i,name='node-'+str(i),url='http://proxy.invalid:8080',enabled=True,fail_count=0,source_id=0) for i in range(1,19)]
source=dict(id=1,name='source-fixture',api_url='https://provider.invalid?password=fixture',enabled=True,active=2,target=2,batch_size=4,fetch_interval_sec=60,soft_ttl_sec=240,hard_ttl_sec=360,probe_interval_sec=30,idle=True,idle_pool=2)
def handle(route):
 u=route.request.url
 if u==BASE+'/admin/' or u==BASE+'/admin/chart.umd.min.js':route.fulfill(path=UI/('index.html' if u.endswith('/') else 'chart.umd.min.js'))
 elif u.endswith('/api/config'):route.fulfill(json={'config':{}})
 elif u.endswith('/api/proxies'):route.fulfill(json={'items':proxies})
 elif u.endswith('/api/proxy-sources'):route.fulfill(json={'items':[source]})
 elif u.endswith('/check'):route.fulfill(json={'id':int(u.split('/')[-2]),'ok':True,'latency_ms':123,'exit_ip':'8.8.4.4'})
 elif u==BASE+'/':route.fulfill(json={'version':'fixture','models':[]})
 else:route.fulfill(json={'items':[]})
with sync_playwright() as pw:
 b=pw.chromium.launch(executable_path=sys.argv[1] if len(sys.argv)>1 else 'C:/Users/Administrator/AppData/Local/hermes/tools/chromium-1254/chrome-win64/chrome.exe')
 p=b.new_page(viewport={'width':1389,'height':797},device_scale_factor=1.575)
 p.route('**/*',handle);p.goto(BASE+'/admin/#proxies');p.locator('#proxyPool').wait_for()
 g=p.evaluate('''() => {const pool=document.querySelector('#proxyPool');return {clipped:[...pool.querySelectorAll('td button')].filter(b=>{let r=b.getBoundingClientRect(),c=b.closest('td').getBoundingClientRect(),wrap=b.closest('.table-scroll')?.getBoundingClientRect()||c;return r.right>Math.min(c.right,wrap.right)+1||r.left<c.left-1}).map(b=>b.textContent),rows:[...pool.querySelectorAll('tbody tr')].filter(r=>r.getBoundingClientRect().bottom<=innerHeight&&r.getBoundingClientRect().top>=0).length,overflow:document.documentElement.scrollWidth-innerWidth}}''')
 print('1389x797',json.dumps(g,ensure_ascii=False));assert not g['clipped'],'proxy actions are clipped';assert g['rows']>=3,'less than 3 rows visible';assert g['overflow']<=1
 out=Path(os.environ['LOCALAPPDATA'])/'Hermes/cache/scratch/proxy-workbench-desktop.png'
 p.screenshot(path=str(out));print('Screenshot:',out)
 p.locator('#proxySources > summary').click();p.wait_for_timeout(150)
 assert p.locator('.source-row .actions button').first.is_visible()
 assert 'fixture' not in p.locator('.source-identity .pre').get_attribute('title')
 p.locator('.source-row .actions button').last.click();p.locator('[data-proxy-menu="edit"]').wait_for();p.locator('.modal [data-act=cancel]').click()
 p.locator('#proxySources > summary').click()
 p.locator('.proxy-actions button').nth(1).click();p.locator('[data-proxy-menu="reset"]').wait_for();p.locator('.modal [data-act=cancel]').click()
 p.locator('[data-proxy-check]').first.click();p.wait_for_timeout(400)
 cell=p.locator('[data-proxy-result="1"]');assert '8.8.4.4' in cell.inner_text(),'exit IP missing';assert '123' in cell.inner_text(),'latency missing'
 p.screenshot(path=str(out))
 p.evaluate('refreshPage()');p.wait_for_timeout(400);assert '8.8.4.4' in p.locator('[data-proxy-result="1"]').inner_text()
 p.evaluate('toggleLang()');p.wait_for_timeout(400);assert '8.8.4.4' in p.locator('[data-proxy-result="1"]').inner_text()
 for w,h in [(1920,1080),(1366,768),(1111,637),(926,531),(820,900),(390,844),(320,700)]:
  p.set_viewport_size({'width':w,'height':h});p.wait_for_timeout(200)
  assert p.evaluate('document.documentElement.scrollWidth-innerWidth')<=1,(w,h,'page overflow')
  assert p.locator('#proxyCheckAll').is_visible()
  bounds=p.evaluate('''() => ({work:document.getElementById('proxyWorkbench').getBoundingClientRect().bottom,list:document.querySelector('.proxy-list').getBoundingClientRect(),cut:[...document.querySelectorAll('.proxy-actions button')].filter(b=>{let r=b.getBoundingClientRect(),td=b.closest('td').getBoundingClientRect();return r.left<td.left-1||r.right>td.right+1}).length})''')
  assert bounds['cut']==0,(w,h,'buttons clipped')
  if w>480:assert bounds['work']<=h+1,(w,h,'workbench exceeds visible height')
  if w==390:p.screenshot(path=str(out.with_name('proxy-workbench-mobile.png')))
 print('Viewport adaptation and stable RTT + exit IP passed')
 for name in ['dashboard','requests','logs','cookies','settings','about']:
  p.set_viewport_size({'width':1389,'height':797});p.evaluate('(name) => switchPage(name,true)',name);p.wait_for_timeout(100)
  assert p.evaluate('document.documentElement.scrollWidth-innerWidth')<=1,name
 print('Other admin pages smoke passed')
 b.close()
