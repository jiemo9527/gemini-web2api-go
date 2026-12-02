const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');
const html = fs.readFileSync(__dirname + '/index.html', 'utf8');
const script = [...html.matchAll(/<script(?![^>]*src)[^>]*>([\s\S]*?)<\/script>/g)][0][1];
function extract(name) {
 let start = script.indexOf('function ' + name + '(');
 assert.notEqual(start, -1, name + ' missing');
 if (script.slice(start - 6, start) === 'async ') start -= 6;
 const end = script.indexOf('\n}', start);
 return script.slice(start, end + 2);
}
const context = vm.createContext({LANG:'zh', escapeHtml:s=>String(s).replaceAll('&','&amp;').replaceAll('<','&lt;').replaceAll('>','&gt;').replaceAll('"','&quot;'),fmt:{ts:n=>'DATE:'+n},Date});
vm.runInContext(extract('renderAccountUsage'),context);
const render = u=>context.renderAccountUsage(u);
assert.match(render(null),/未查询/);
assert.match(render({status:'unsupported',pools:[]}),/未提供/);
const ws=render({status:'unsupported',workspace:true,pools:[]});assert.match(ws,/Workspace/);assert.match(ws,/官方不提供用量/);
assert.match(render({status:'error',error:'Cookie 已失效（页面没有登录态），请重新导入',pools:[]}),/Cookie 已失效/);
const actual=render({status:'ok',fetched_at:1,pools:[{pool_type:'GXU_FIVE_HOURLY',used_percent:100,reset_at:1900000000},{pool_type:'GXU_WEEKLY',used_percent:8.483465,reset_at:1900500000}]});
assert.match(actual,/五小时/);assert.match(actual,/每周/);assert.match(actual,/100%/);assert.match(actual,/8.5%/);assert.match(actual,/DATE:1900000000/);assert.match(actual,/meter/);assert.match(actual,/aria-label/);
const stale=render({status:'error',error:'<img onerror="bad">',fetched_at:1,pools:[{pool_type:'GXU_WEEKLY',used_percent:20,reset_at:1}]});
assert.match(stale,/旧数据/);assert.ok(!stale.includes('<img'));assert.match(stale,/已到重置时间/);
const tier=render({status:'ok',subscription_tier:'TIER1',pools:[]});assert.match(tier,/套餐：Pro \(TIER1\)/);
assert.match(render({status:'ok',subscription_tier:'<b>X</b>',pools:[]}),/&lt;b&gt;X/);
context.LANG='en';assert.match(render({status:'ok',subscription_tier:'TIER2',pools:[]}),/Plan: TIER2/);assert.match(render({status:'ok',pools:[{pool_type:'GXU_FIVE_HOURLY',used_percent:0,reset_at:1900000000}]}),/5-hour/);
// Compile only repository-owned inline script; no external content or interpolation.
new Function(script);
async function testManualBeatsQueuedCache() {
 const cells = [1,2,3].map(id => ({dataset:{usageAccount:String(id)},isConnected:true,setAttribute(){},removeAttribute(){}}));
 const requests = [];
 const ui = vm.createContext({LANG:'zh',currentPage:'cookies',
  document:{querySelectorAll:()=>cells,getElementById:id=>cells[Number(id.split('-').at(-1))-1]},
  renderAccountUsage:d=>d.status,
  fetch:(url,{method})=>new Promise(resolve=>requests.push({id:Number(url.split('/').at(-2)),method,reply:status=>resolve({ok:true,json:async()=>({status})})}))});
 vm.runInContext(extract('loadAccountUsage')+'\n'+extract('loadVisibleAccountUsage'),ui);
 const queued=ui.loadVisibleAccountUsage();
 const manual1=ui.loadAccountUsage(1,{}), manual3=ui.loadAccountUsage(3,{});
 requests.find(r=>r.method==='GET'&&r.id===1).reply('not_fetched');
 await new Promise(setImmediate);
 const queued3=requests.find(r=>r.method==='GET'&&r.id===3);
 if(queued3) queued3.reply('not_fetched');
 for(const r of requests.filter(r=>r.method==='POST'||r.id===2)) r.reply('ok');
 await Promise.all([queued,manual1,manual3]);
 assert.equal(cells[0].innerHTML,'ok','in-flight cache cannot overwrite manual usage');
 assert.equal(cells[2].innerHTML,'ok','queued cache cannot suppress manual usage');
 assert.equal(queued3,undefined,'skip queued cache after a manual query starts');
}
testManualBeatsQueuedCache().then(()=>console.log('account usage UI: all assertions passed; inline JavaScript syntax OK')).catch(err=>{console.error(err);process.exitCode=1;});
