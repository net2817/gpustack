package console

// pageHTML 控制台单页（12 视图：节点/模型/模型目录/LoRA/后端/配额/用户/计费/任务/用量/追踪/审计）。
// 风格对齐 Prime 统一 API 网关（prime-llm-hz.healthprime.cn）设计系统：
// 浅色玻璃拟态（--surface rgba(255,255,255,.8) + backdrop blur）、#2563eb 纯蓝主色、Outfit 字体、20/16/13px 圆角。
// 品牌图标占位符 __BRAND_ICON__ 在 page() 中替换为 BrandIconPNG（Prime 同款 SVG）。
// 注意：本串为 Go 原始字符串字面量，内部 JS 禁止出现反引号与 ${}。
const pageHTML = `<!doctype html><html lang="zh"><head><meta charset="utf-8">
<title>PRIME 算力平台控制台 · 璞睿</title>
<style>
:root{--pg-accent:#2563eb;--pg-accent-strong:#1d4ed8;--pg-accent-soft:rgba(37,99,235,.1);--pg-ink:#0f172a;--pg-ink-soft:#64748b;--pg-line:rgba(148,163,184,.22);--pg-surface:rgba(255,255,255,.8);--pg-shadow:0 12px 32px rgba(15,23,42,.06),0 2px 8px rgba(15,23,42,.04)}
*{box-sizing:border-box}
body{margin:0;font-family:"Outfit","PingFang SC","Hiragino Sans GB","Microsoft YaHei","Segoe UI",sans-serif;color:var(--pg-ink);background:radial-gradient(circle at 0% 0%,rgba(37,99,235,.06),transparent 28%),linear-gradient(180deg,#f4f7fb,#eef3fb);min-height:100vh}
.topbar{position:sticky;top:0;z-index:30;display:flex;align-items:center;gap:14px;padding:12px 24px;background:var(--pg-surface);backdrop-filter:blur(20px);-webkit-backdrop-filter:blur(20px);border-bottom:1px solid var(--pg-line)}
.topbar img{width:40px;height:36px;display:block;border-radius:10px}
.lockup{font-size:19px;font-weight:700;letter-spacing:.3px;color:var(--pg-ink)}
.topbar .sep{width:1px;height:22px;background:var(--pg-line);margin:0 4px}
.topbar .sub{color:var(--pg-ink-soft);font-size:13px}
.topbar .who{margin-left:auto;color:var(--pg-ink-soft);font-size:12px;display:flex;align-items:center;gap:10px}
.topbar .who button{padding:5px 12px;border:1px solid var(--pg-line);border-radius:9px;background:transparent;color:var(--pg-ink-soft);cursor:pointer}
.topbar .who button:hover{border-color:var(--pg-accent);color:var(--pg-accent)}
.tabs{display:flex;gap:2px;padding:10px 24px;flex-wrap:wrap}
.tabs button{padding:8px 16px;border:0;border-radius:10px;background:transparent;color:var(--pg-ink-soft);cursor:pointer;font-size:14px;transition:all .15s}
.tabs button:hover{color:var(--pg-accent);background:var(--pg-accent-soft)}
.tabs button.on{background:var(--pg-accent);color:#fff;font-weight:600}
.wrap{padding:6px 24px 30px;max-width:1280px;margin:0 auto}
table{width:100%;border-collapse:separate;border-spacing:0;font-size:13.5px;margin:8px 0;background:var(--pg-surface);border-radius:14px;overflow:hidden;box-shadow:var(--pg-shadow)}
th,td{padding:9px 14px;text-align:left;border-bottom:1px solid var(--pg-line)}
th{color:var(--pg-ink-soft);font-weight:600;font-size:12px;text-transform:uppercase;letter-spacing:.4px;background:rgba(244,247,251,.6)}
tr:last-child td{border-bottom:0}
tr:hover td{background:var(--pg-accent-soft)}
.badge{padding:2px 10px;border-radius:999px;font-size:12px;font-weight:500;display:inline-block;white-space:nowrap}
.b-ok{background:rgba(16,185,129,.12);color:#059669}.b-bad{background:rgba(220,38,38,.1);color:#dc2626}.b-warn{background:rgba(245,158,11,.12);color:#d97706}.b-info{background:var(--pg-accent-soft);color:var(--pg-accent)}
pre{background:var(--pg-ink);color:#e2e8f0;padding:14px;border-radius:12px;font-size:12px;overflow:auto;max-height:360px;white-space:pre-wrap;font-family:"JetBrains Mono",SFMono-Regular,monospace}
form{display:flex;flex-wrap:wrap;gap:10px;align-items:end;margin:10px 0;padding:14px;background:var(--pg-surface);border-radius:14px;box-shadow:var(--pg-shadow)}
form label{display:flex;flex-direction:column;font-size:12px;color:var(--pg-ink-soft);gap:4px;font-weight:500}
form input,form select{background:#fff;border:1px solid var(--pg-line);color:var(--pg-ink);border-radius:10px;padding:8px 12px;font-size:13px;min-width:130px;outline:none;transition:border-color .15s}
form input:focus,form select:focus{border-color:var(--pg-accent)}
form button{padding:8px 16px;border:0;border-radius:10px;background:var(--pg-accent);color:#fff;cursor:pointer;font-weight:600}
form button:hover{background:var(--pg-accent-strong)}
form button.ghost{background:transparent;color:var(--pg-ink-soft);border:1px solid var(--pg-line)}
h3{margin:20px 0 6px;font-size:16px;font-weight:700;color:var(--pg-ink)}
.muted{color:var(--pg-ink-soft);font-size:12px}
.btn{padding:4px 12px;border:0;border-radius:9px;background:var(--pg-accent-soft);color:var(--pg-accent);cursor:pointer;font-size:12px;font-weight:600;margin-right:6px}
.btn:hover{background:var(--pg-accent);color:#fff}
.btn.ghost{background:transparent;color:var(--pg-ink-soft);border:1px solid var(--pg-line)}
.login{position:fixed;inset:0;z-index:60;background:radial-gradient(circle at 0% 0%,rgba(37,99,235,.06),transparent 28%),linear-gradient(180deg,#f4f7fb,#e3e9f5);display:flex;align-items:center;justify-content:center}
.login .card{background:rgba(255,255,255,.72);backdrop-filter:blur(20px);-webkit-backdrop-filter:blur(20px);border-radius:24px;box-shadow:0 12px 32px rgba(15,23,42,.06),0 2px 8px rgba(15,23,42,.04);padding:40px 44px;width:420px}
.login .card .brandrow{display:flex;align-items:center;gap:14px;margin-bottom:22px}
.login .card .brandrow img{width:52px;height:48px;border-radius:14px}
.login .card .brandrow .bt{font-size:20px;font-weight:700;color:var(--pg-ink)}
.login .card .brandrow .bc{font-size:12px;color:var(--pg-ink-soft)}
.login .card h1{margin:0 0 6px;font-size:26px;font-weight:700;color:var(--pg-ink)}
.login .card .sub{color:var(--pg-ink-soft);font-size:14px;margin-bottom:24px}
.login .card label{display:block;font-size:13px;font-weight:600;color:var(--pg-ink);margin:14px 0 6px}
.login .card input{width:100%;box-sizing:border-box;background:rgba(255,255,255,.72);border:1px solid var(--pg-line);color:var(--pg-ink);border-radius:13px;padding:11px 14px;font-size:14px;outline:none;transition:border-color .15s}
.login .card input:focus{border-color:var(--pg-accent);box-shadow:0 0 0 3px var(--pg-accent-soft)}
.login .card button{width:100%;padding:12px;border:0;border-radius:13px;background:linear-gradient(135deg,#2563eb,#1d4ed8);color:#fff;font-size:15px;font-weight:600;cursor:pointer;margin-top:20px;box-shadow:0 16px 32px rgba(37,99,235,.2);transition:transform .15s}
.login .card button:hover{transform:translateY(-1px)}
.login .card .err{color:#dc2626;font-size:12px;min-height:16px;margin:8px 0 0}
.login .card .hint{color:var(--pg-ink-soft);font-size:11.5px;margin-top:16px;line-height:1.7}
.foot{color:var(--pg-ink-soft);font-size:11px;text-align:center;padding:18px 0 26px;opacity:.8}
.foot b{font-weight:600}
body.loggedout .topbar,body.loggedout .tabs,body.loggedout .wrap,body.loggedout .foot{display:none}
</style></head><body>
<div id="login" class="login" style="display:none">
  <div class="card">
    <div class="brandrow"><img style="width:52px;height:48px;border-radius:14px" src="__BRAND_ICON__" alt="brand"><div><div class="bt">PRIME</div><div class="bc">璞睿 · 算力平台</div></div></div>
    <h1>登录</h1>
    <div class="sub">登录您的账户以继续</div>
    <label for="login-user">用户名</label>
    <input id="login-user" type="text" placeholder="请输入用户名" autocomplete="username">
    <label for="login-pw">密码</label>
    <input id="login-pw" type="password" placeholder="请输入密码" autocomplete="current-password" onkeydown="if(event.key==='Enter')doLogin()">
    <button onclick="doLogin()">进入控制台</button>
    <p class="err" id="login-err"></p>
    <p class="hint">管理员：用户名留空，密码填服务端 -admin-keys 管理 Key<br>普通用户：本地账号（A4）或 LDAP/OIDC 账号</p>
  </div>
</div>
<div class="topbar">
  <img src="__BRAND_ICON__" alt="brand">
  <span class="lockup">PRIME</span>
  <span class="sep"></span><span class="sub">算力平台控制台</span>
  <span class="who"><span id="who-key"></span><button onclick="logout()">退出</button></span>
</div>
<div class="tabs">
<button class="on" data-v="nodes">节点</button><button data-v="models">模型</button><button data-v="deployments">部署</button>
<button data-v="catalog">模型目录</button><button data-v="lora">LoRA</button>
<button data-v="engines">后端</button><button data-v="quota">配额</button><button data-v="users">用户</button><button data-v="billing">计费</button><button data-v="gateway">网关</button><button data-v="jobs">任务</button>
<button data-v="usage">用量</button><button data-v="biz">业务分析</button><button data-v="hpo">调参评测</button><button data-v="trace">追踪</button><button data-v="audit">审计</button>
</div><div class="wrap" id="view">加载中…</div>
<div class="foot">© 2026 <b>璞睿 PRIME</b> · PRIME 算力平台 · 自研控制面</div>
<script>
let key = localStorage.getItem('ai-stack-admin-key') || '';
function hdr(){return {'X-API-Key':key,'Content-Type':'application/json'};}
async function j(url,opts){
  const r = await fetch(url, Object.assign({headers:hdr()},opts||{}));
  const txt = await r.text();
  let d;
  try{ d = JSON.parse(txt); }catch(e){ d = {error: txt || ('HTTP '+r.status)}; }
  if(!r.ok && !d.error){d.error='HTTP '+r.status;}
  if(r.status===401 && url!=='/api/auth'){ key=''; localStorage.removeItem('ai-stack-admin-key'); showLogin(); }
  return {ok:r.ok, data:d};
}
function esc(s){return String(s==null?'':s).replace(/[&<>"]/g,function(c){return {'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;'}[c];});}
function tbl(cols, rows){
  if(!rows || !rows.length){return '<p class="muted">暂无数据</p>';}
  let h='<table><tr>';
  cols.forEach(function(c){h+='<th>'+c.t+'</th>';});
  h+='<th></th></tr>';
  rows.forEach(function(row,i){
    h+='<tr>';
    cols.forEach(function(c){h+='<td>'+c.f(row,i)+'</td>';});
    h+='<td></td></tr>';
  });
  return h+'</table>';
}
function badge(st){
  const cls = (st==='ready'||st==='online'||st==='running'||st==='done')?'b-ok':((st==='failed'||st==='unavailable')?'b-bad':'b-warn');
  return '<span class="badge '+cls+'">'+esc(st)+'</span>';
}
function act(fn){return '<button class="btn" onclick="'+fn+'">删除</button>';}
let today = new Date().toISOString().slice(0,10).replace(/-/g,'');

// ---------- 各视图 ----------
const views = {};

views.nodes = async function(el){
  const r = await j('/api/nodes');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  const rows = (r.data||[]).map(function(n){
    n.gpu_count = (n.gpus||[]).length; return n;
  });
  // 主表：节点行
  let html = tbl([
    {t:'节点', f:n=>esc(n.id)},
    {t:'主机名', f:n=>esc(n.hostname)},
    {t:'状态', f:n=>badge(n.status)},
    {t:'模式', f:n=>esc(n.mode)},
    {t:'GPU', f:n=>esc(n.gpu_count)},
    {t:'显存合计', f:n=>{var u=0,t=0;(n.gpus||[]).forEach(function(g){u+=g.used_mb||0;t+=g.vram_mb||0;});return t?esc(Math.round(u/1024)+'G / '+Math.round(t/1024)+'G'):'—';}},
    {t:'心跳', f:n=>esc((n.last_seen||'').replace('T',' '))}
  ], rows);
  // 单卡明细展开（GPU 指标已采集，此前未展示——12-17 核对报告半天级项）
  html += '<h3 style="margin-top:18px">单卡明细</h3>' + tbl([
    {t:'节点', f:g=>esc(g.nid)},
    {t:'卡号', f:g=>esc(g.index)},
    {t:'型号', f:g=>esc(g.model)},
    {t:'显存', f:g=>esc((g.used_mb||0)+' / '+(g.vram_mb||0)+' MiB')},
    {t:'利用率', f:g=>esc((g.util_pct!=null?g.util_pct:'—')+'%')},
    {t:'温度', f:g=>esc((g.temp_c!=null?g.temp_c:'—')+'℃')},
    {t:'功耗', f:g=>esc((g.power_w!=null?g.power_w:'—')+' W')},
    {t:'驱动', f:g=>esc(g.driver||'—')}
  ], (r.data||[]).flatMap(function(n){return (n.gpus||[]).map(function(g){g.nid=n.id;return g;});}));
  el.innerHTML = html;
};

views.models = async function(el){
  const r = await j('/api/models');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  let html = '<h3>已导入模型</h3>' + tbl([
    {t:'模型', f:m=>esc(m.name+'@'+m.version)},
    {t:'状态', f:m=>badge(m.status)},
    {t:'来源', f:m=>esc(m.source)},
    {t:'参数B', f:m=>esc(m.params_b)},
    {t:'位宽', f:m=>esc(m.bits)},
    {t:'上下文', f:m=>esc(m.ctx_len)},
    {t:'引擎', f:m=>esc(m.engine)},
    {t:'大小MB', f:m=>esc(m.size_mb)},
    {t:'错误', f:m=>esc(m.error||'-')}
  ], r.data);
  html += '<h3>导入模型</h3><form id="mf">'
    + lbl('name','m-name') + lbl('version','m-ver') + lbl('source (hf://…/ms://…/s3://…/file://…)','m-src')
    + lbl('params_b','m-pb') + lbl('bits','m-bits') + lbl('ctx_len','m-ctx') + lbl('engine','m-eng')
    + '<button type="button" onclick="importModel()">导入</button></form>'
    + '<p class="muted">来源支持 HuggingFace（-hf-endpoint 可换内网镜像）/ ModelScope / MinIO(SigV4) / 本地路径；导入即后台预下载，ready 后可调度。</p>';
  el.innerHTML = html;
};
function lbl(name,id){return '<label>'+name+'<input id="'+id+'"></label>';}
async function importModel(){
  const body = JSON.stringify({
    name:v('m-name'), version:v('m-ver'), source:v('m-src'),
    params_b:parseFloat(v('m-pb')||'0'), bits:parseInt(v('m-bits')||'16'),
    ctx_len:parseInt(v('m-ctx')||'0'), engine:v('m-eng')||'vllm'
  });
  const r = await j('/api/models',{method:'POST',body:body});
  alert(r.ok?'已提交导入（后台预下载）':'失败: '+(r.data.error||JSON.stringify(r.data)));
  load('models');
}
function v(id){const e=document.getElementById(id);return e?e.value.trim():'';}

views.catalog = async function(el){
  el.innerHTML = '<h3>模型目录（N-7：下载前即可估显存/预填导入）</h3>'
    + '<form onsubmit="return false;"><label>搜索（name/family/repo）<input id="cat-q" oninput="renderCatalog()"></label></form>'
    + '<div id="cat-t">加载中…</div><p class="muted">数据=官方公开参数量与上下文；院内特有模型经 -catalog JSON 登记扩展。预填后到「模型」页提交导入。</p>';
  renderCatalog();
};
async function renderCatalog(){
  const q = v('cat-q');
  const r = await j('/api/catalog'+(q?'?q='+encodeURIComponent(q):''));
  const el = document.getElementById('cat-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([
    {t:'名称', f:e=>esc(e.name)},
    {t:'用途', f:e=>esc(e.type)},
    {t:'家族', f:e=>esc(e.family)},
    {t:'参数B', f:e=>esc(e.params_b)},
    {t:'位宽', f:e=>esc(e.bits)},
    {t:'上下文', f:e=>esc(e.ctx_len)},
    {t:'HF repo', f:e=>esc(e.repo_hf||'-')},
    {t:'MS repo', f:e=>esc(e.repo_ms||'-')},
    {t:'备注', f:e=>esc(e.notes||'')},
    {t:'操作', f:e=>'<button class="btn" onclick="deployFromCatalog(\''+esc(e.name)+'\')">一键部署</button>'}
  ], r.data);
}
async function deployFromCatalog(name){
  const ver = prompt('版本（默认今天）', today);
  if(ver===null) return;
  const reps = prompt('副本数', '1');
  if(reps===null) return;
  const r = await j('/api/catalog/'+encodeURIComponent(name)+'/deploy',{method:'POST',body:JSON.stringify({version:ver||today, replicas:parseInt(reps||'1')})});
  alert(r.ok?'已一键部署：模型导入 + Deployment 已创建（模型就绪后自动拉起副本）':'失败: '+(r.data.error||JSON.stringify(r.data)));
  if(r.ok) load('deployments');
}

views.lora = async function(el){
  const r = await j('/api/lora');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  let html = '<h3>LoRA Adapter（N-6：注册→预下载→挂载→网关回注）</h3>' + tbl([
    {t:'Adapter', f:a=>esc(a.name+'@'+a.version)},
    {t:'基模型', f:a=>esc(a.base_model)},
    {t:'Rank', f:a=>esc(a.rank)},
    {t:'状态', f:a=>badge(a.status)},
    {t:'大小MB', f:a=>esc(a.size_mb||'-')},
    {t:'目标模块', f:a=>esc(a.target_modules||'-')},
    {t:'错误', f:a=>esc(a.error||'-')},
    {t:'', f:a=>act("delLora('"+esc(a.name)+"','"+esc(a.version)+"')")}
  ], r.data);
  html += '<h3>注册 Adapter</h3><form>'
    + lbl('name','l-name') + lbl('version','l-ver') + lbl('base_model','l-base')
    + lbl('source (hf://…/file://…)','l-src') + lbl('rank','l-rank') + lbl('target_modules','l-mods')
    + '<button type="button" onclick="regLora()">注册</button></form>'
    + '<p class="muted">注册后自动拉取权重；网关按 -gw-adapters 配置把 model=adapter 名的请求回注到挂载该 adapter 的基模型路由。</p>';
  el.innerHTML = html;
};
async function regLora(){
  const body = JSON.stringify({name:v('l-name'),version:v('l-ver'),base_model:v('l-base'),
    source:v('l-src'),rank:parseInt(v('l-rank')||'8'),target_modules:v('l-mods')});
  const r = await j('/api/lora',{method:'POST',body:body});
  alert(r.ok?'已注册（后台拉取）':'失败: '+(r.data.error||JSON.stringify(r.data)));
  load('lora');
}
async function delLora(name,ver){
  if(!confirm('删除 '+name+'@'+ver+'（含权重）？'))return;
  const r = await j('/api/lora/'+encodeURIComponent(name)+'/'+encodeURIComponent(ver),{method:'DELETE'});
  if(!r.ok){alert('失败: '+(r.data.error||'')); }
  load('lora');
}

views.engines = async function(el){
  const r = await j('/api/engines');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = '<h3>推理后端（权重格式决定可用引擎）</h3>' + tbl([
    {t:'引擎', f:b=>esc(b.name)},
    {t:'展示名', f:b=>esc(b.display)},
    {t:'镜像', f:b=>esc(b.image)},
    {t:'权重格式', f:b=>esc((b.formats||[]).join(', '))},
    {t:'OpenAI 兼容', f:b=>b.openai_compat?'<span class="badge b-ok">是</span>':'<span class="badge b-bad">否</span>'},
    {t:'端口', f:b=>esc(b.default_port)},
    {t:'TP 上限', f:b=>esc(b.max_tp)},
    {t:'说明', f:b=>esc(b.notes||'')}
  ], r.data)
  + '<p class="muted">GGUF 权重（llama.cpp 单文件量化，Q4_K_M 等）请选 llamacpp 后端；vllm/sglang 只吃 safetensors。导入时引擎↔格式不匹配即拒绝。</p>';
};

views.quota = async function(el){
  el.innerHTML = '<h3>项目配额（限额：GPU 卡数 / 并发任务数）</h3>'
    + '<div id="q-t">加载中…</div>'
    + '<h3>设置 / 新建配额</h3><form onsubmit="return false;">'
    + lbl('project','q-proj') + lbl('max_gpus (0=不限)','q-gpus') + lbl('max_jobs (0=不限)','q-jobs')
    + '<button type="button" onclick="setQuota()">保存</button></form>'
    + '<p class="muted">超配额任务自动排队并显示 ETA；key 级网关限额（rpm/tpm/并发/月度token）在 -gw-keys 配置。</p>';
  renderQuota();
};
async function renderQuota(){
  const r = await j('/api/quota');
  const el = document.getElementById('q-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([
    {t:'项目', f:x=>esc(x.project)},
    {t:'GPU 上限', f:x=>esc(x.max_gpus===0?'不限':x.max_gpus)},
    {t:'并发任务上限', f:x=>esc(x.max_jobs===0?'不限':x.max_jobs)}
  ], r.data);
}
async function setQuota(){
  const p = v('q-proj');
  if(!p){alert('project 必填');return;}
  const r = await j('/api/quota/'+encodeURIComponent(p),{method:'PUT',body:JSON.stringify({
    max_gpus:parseInt(v('q-gpus')||'0'), max_jobs:parseInt(v('q-jobs')||'0')})});
  alert(r.ok?'已保存':'失败: '+(r.data.error||''));
  if(r.ok) load('quota');
}

views.users = async function(el){
  el.innerHTML = '<h3>用户（A4：本地用户管理；LDAP/OIDC 用户登录后自动登记）</h3>'
    + '<div id="u2-t">加载中…</div>'
    + '<h3>创建用户</h3><form onsubmit="return false;">'
    + lbl('username','nu-name') + lbl('display_name','nu-disp') + lbl('org','nu-org')
    + lbl('role (admin/sre/developer/viewer)','nu-role') + lbl('password (本地认证，≥8位)','nu-pw')
    + '<button type="button" onclick="createUser()">创建</button></form>'
    + '<p class="muted">停用用户立即失效登录；改角色需重新登录生效。LDAP/OIDC 模式下用户由 IdP 认证、此处仅管角色与归属。</p>';
  renderUsers();
};
async function renderUsers(){
  const r = await j('/api/users');
  const el = document.getElementById('u2-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([
    {t:'用户', f:u=>esc(u.username)},
    {t:'显示名', f:u=>esc(u.display_name)},
    {t:'组织', f:u=>esc(u.org||'-')},
    {t:'角色', f:u=>'<span class="badge '+(u.role==='admin'?'b-ok':(u.role==='viewer'?'b-warn':''))+'">'+esc(u.role)+'</span>'},
    {t:'来源', f:u=>esc(u.source)},
    {t:'状态', f:u=>u.disabled?'<span class="badge b-bad">停用</span>':'<span class="badge b-ok">启用</span>'},
    {t:'操作', f:u=>'<button class="btn" onclick="toggleUser(\''+esc(u.username)+'\','+(!u.disabled)+')">'+(u.disabled?'启用':'停用')+'</button>'
      +'<button class="btn" onclick="promoteUser(\''+esc(u.username)+'\')">升admin</button>'
      +'<button class="btn" onclick="delUser(\''+esc(u.username)+'\')">删除</button>'}
  ], r.data);
}
async function createUser(){
  const body = JSON.stringify({username:v('nu-name'),display_name:v('nu-disp'),org:v('nu-org'),
    role:v('nu-role')||'viewer',password:v('nu-pw')});
  const r = await j('/api/users',{method:'POST',body:body});
  alert(r.ok?'已创建':'失败: '+(r.data.error||''));
  if(r.ok) load('users');
}
async function toggleUser(name,cur){
  const r = await j('/api/users/'+encodeURIComponent(name)+'/disable',{method:'POST',body:JSON.stringify({disabled:cur})});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('users');
}
async function promoteUser(name){
  if(!confirm('将 '+name+' 升为 admin？'))return;
  const r = await j('/api/users/'+encodeURIComponent(name)+'/role',{method:'POST',body:JSON.stringify({role:'admin'})});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('users');
}
async function delUser(name){
  if(!confirm('删除用户 '+name+'？'))return;
  const r = await j('/api/users/'+encodeURIComponent(name),{method:'DELETE'});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('users');
}

views.billing = async function(el){
  el.innerHTML = '<h3>模型价格（USD / 1M tokens；cached 0=按输入价；multiplier 倍率）</h3>'
    + '<div id="bp-t">加载中…</div>'
    + '<h3>设置价格</h3><form onsubmit="return false;">'
    + lbl('model','bp-model') + lbl('price_in','bp-in') + lbl('price_cached','bp-cached') + lbl('price_out','bp-out') + lbl('multiplier','bp-mul')
    + '<button type="button" onclick="setPrice()">保存</button></form>'
    + '<h3>Key 额度（μ$：1 美元 = 1,000,000）</h3><div id="bq-t">加载中…</div>'
    + '<h3>设置 / 充值</h3><form onsubmit="return false;">'
    + lbl('key 名','bq-name') + lbl('remain_mu','bq-remain') + '<button type="button" onclick="setQuota2()">设置</button>'
    + '<button type="button" class="ghost" onclick="topup()">充值</button></form>'
    + '<p class="muted">网关按 usage×价格自动扣费；超额返回 429。unlimited Key 不计费扣额（仍记 used）。</p>';
  renderPrices(); renderKeyQuota();
};
async function renderPrices(){
  const r = await j('/api/prices');
  const el = document.getElementById('bp-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([
    {t:'模型', f:p=>esc(p.model)},
    {t:'输入 $/1M', f:p=>esc(p.price_in)},
    {t:'缓存 $/1M', f:p=>esc(p.price_cached)},
    {t:'输出 $/1M', f:p=>esc(p.price_out)},
    {t:'倍率', f:p=>esc(p.multiplier)},
    {t:'', f:p=>'<button class="btn" onclick="delPrice(\''+esc(p.model)+'\')">删除</button>'}
  ], r.data);
}
async function setPrice(){
  const body = JSON.stringify({model:v('bp-model'),price_in:parseFloat(v('bp-in')||'0'),
    price_cached:parseFloat(v('bp-cached')||'0'),price_out:parseFloat(v('bp-out')||'0'),
    multiplier:parseFloat(v('bp-mul')||'1')});
  const r = await j('/api/prices',{method:'POST',body:body});
  alert(r.ok?'已保存':'失败: '+(r.data.error||''));
  if(r.ok) load('billing');
}
async function delPrice(m){
  if(!confirm('删除 '+m+' 的价格？'))return;
  const r = await j('/api/prices/'+encodeURIComponent(m),{method:'DELETE'});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('billing');
}
async function renderKeyQuota(){
  const r = await j('/api/keyquota');
  const el = document.getElementById('bq-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([
    {t:'Key 名', f:q=>esc(q.name)},
    {t:'剩余 μ$', f:q=>esc(q.remain)},
    {t:'已用 μ$', f:q=>esc(q.used)},
    {t:'剩余 $', f:q=>esc((q.remain/1e6).toFixed(4))},
    {t:'不限额', f:q=>q.unlimited?'是':'否'}
  ], r.data);
}
async function setQuota2(){
  const r = await j('/api/keyquota',{method:'POST',body:JSON.stringify({
    name:v('bq-name'),remain_mu:parseInt(v('bq-remain')||'0'),unlimited:false})});
  alert(r.ok?'已设置':'失败: '+(r.data.error||''));
  if(r.ok) load('billing');
}
async function topup(){
  const r = await j('/api/keyquota/'+encodeURIComponent(v('bq-name'))+'/topup',{method:'POST',body:JSON.stringify({
    delta_mu:parseInt(v('bq-remain')||'0')})});
  alert(r.ok?'已充值':'失败: '+(r.data.error||''));
  if(r.ok) load('billing');
}

views.jobs = async function(el){
  const r = await j('/api/jobs');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = '<h3>任务（dev/train，公平队列）</h3>' + tbl([
    {t:'任务', f:t=>esc(t.id)},
    {t:'类型', f:t=>esc(t.kind)},
    {t:'项目', f:t=>esc(t.project)},
    {t:'状态', f:t=>badge(t.status)},
    {t:'GPU', f:t=>esc(t.gpus)},
    {t:'提交', f:t=>esc((t.submitted_at||'').replace('T',' '))}
  ], r.data);
};

views.usage = async function(el){
  el.innerHTML = '<h3>项目用量</h3><form onsubmit="return false;">'
    + '<label>项目名（空=全部）<input id="u-proj"></label>'
    + '<button type="button" onclick="renderUsage()">查询</button></form><div id="u-t"></div>'
    + '<h3>用量成本（usage × 价格表；口径同计费）</h3><form onsubmit="return false;">'
    + '<label>时间窗(小时，0=全部)<input id="c-hours" value="24"></label>'
    + '<button type="button" onclick="renderUsageCost()">刷新</button></form><div id="c-t">加载中…</div>'
    + '<h3>卡时（Deployment 副本 GPU·小时）</h3><form onsubmit="return false;">'
    + '<label>时间窗(小时，0=全部)<input id="g-hours" value="24"></label>'
    + '<button type="button" onclick="renderGpuHours()">刷新</button></form><div id="g-t">加载中…</div>';
  renderUsage(); renderUsageCost(); renderGpuHours();
};

// 业务分析（F-B-02）：主题聚类（规则分类）+ 反馈标签 + A/B 实验 + FOCUS 导出。
views.biz = async function(el){
  el.innerHTML = '<h3>主题聚类（请求自动分类；对标 Langfuse topics）</h3>'
    + '<form onsubmit="return false;"><label>时间窗(小时)<input id="bz-hours" value="24"></label>'
    + '<button type="button" onclick="renderTopics()">刷新</button></form><div id="bz-t">加载中…</div>'
    + '<h3>反馈标签（业务方 up/down/flag）</h3><form onsubmit="return false;">'
    + '<label>路由名<input id="fb-route"></label><label>标签'
    + '<select id="fb-label"><option>up</option><option>down</option><option>flag</option></select></label>'
    + '<label>备注<input id="fb-comment"></label>'
    + '<button type="button" onclick="addFeedback()">提交</button></form><div id="fb-t">加载中…</div>'
    + '<h3>A/B 实验（模型/提示词两臂对比）</h3><div id="ab-t">加载中…</div>'
    + '<h3>FOCUS 1.3 成本导出（Bill 聚合列语义）</h3><div id="fo-t">加载中…</div>';
  renderTopics(); renderFeedback(); renderAB(); renderFocus();
};
async function renderTopics(){
  const h = v('bz-hours')||'24';
  const r = await j('/api/v1/insight/topics?hours='+encodeURIComponent(h));
  const el = document.getElementById('bz-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  const topics = r.data.topics||[];
  el.innerHTML = topics.length ? tbl([
    {t:'主题', f:x=>esc(x.topic)},
    {t:'请求数', f:x=>esc(x.count)},
    {t:'占比', f:x=>esc(x.pct!=null?(x.pct*100).toFixed(1)+'%':'-')},
    {t:'错误率', f:x=>x.err_rate!=null?esc((x.err_rate*100).toFixed(1)+'%'):'-'}
  ], topics) : '<p class="muted">窗口内无请求数据</p>';
}
async function renderFeedback(){
  const r = await j('/api/v1/insight/feedback');
  const el = document.getElementById('fb-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  const fb = r.data.feedback||[];
  el.innerHTML = fb.length ? tbl([
    {t:'时间', f:x=>esc((x.created_at||'').replace('T',' '))},
    {t:'路由', f:x=>esc(x.route)},
    {t:'标签', f:x=>{const cls=x.label==='up'?'b-ok':(x.label==='down'?'b-bad':'b-warn');return '<span class="badge '+cls+'">'+esc(x.label)+'</span>';}},
    {t:'备注', f:x=>esc(x.comment||'-')},
    {t:'Key', f:x=>esc(x.key_id||'-')}
  ], fb) : '<p class="muted">暂无反馈</p>';
}
async function addFeedback(){
  const body = {route: v('fb-route'), label: v('fb-label'), comment: v('fb-comment')};
  if(!body.route){alert('请填路由名');return;}
  const r = await j('/api/v1/insight/feedback',{method:'POST',body:JSON.stringify(body)});
  if(r.ok){ renderFeedback(); } else { alert('失败: '+(r.data.error||'')); }
}
async function renderAB(){
  const r = await j('/api/v1/abtests');
  const el = document.getElementById('ab-t');
  if(!r.ok){el.innerHTML='<p class="muted">A/B 端点未启用（'+esc(r.data.error)+'）</p>';return;}
  const rows = r.data.tests || r.data || [];
  el.innerHTML = rows.length ? tbl([
    {t:'实验', f:x=>esc(x.name)},
    {t:'路由', f:x=>esc(x.route)},
    {t:'状态', f:x=>badge(x.status)},
    {t:'创建', f:x=>esc((x.created_at||'').replace('T',' '))}
  ], rows) : '<p class="muted">暂无实验</p>';
}
async function renderFocus(){
  const r = await j('/api/v1/focus/export');
  const el = document.getElementById('fo-t');
  if(!r.ok){el.innerHTML='<p class="muted">FOCUS 导出未启用（'+esc(r.data.error)+'）</p>';return;}
  const rows = r.data.rows || r.data || [];
  el.innerHTML = rows.length ? tbl([
    {t:'账期', f:x=>esc(x.BillingPeriod)},
    {t:'费用类别', f:x=>esc(x.ChargeCategory)},
    {t:'路由/SKU', f:x=>esc(x.SkuPriceId||x.route)},
    {t:'成本 $', f:x=>esc((x.CostUsd ?? x.cost_usd ?? 0).toString())}
  ], rows) + '<p class="muted">FOCUS 1.3 列语义（BillingPeriod/ChargeCategory/SkuPriceId）</p>' : '<p class="muted">暂无账期数据</p>';
}

// HPO sweep 视图（F-H-01/F-H-02：网格调参 + 评测驱动排序）
views.hpo = async function(el){
  el.innerHTML = '<h3>HPO 调参 sweep（网格展开 → trial 子任务 → 评测排序）</h3><div id="hp-t">加载中…</div>'
    + '<h3>评测记录（evals）</h3><div id="ev-t">加载中…</div>';
  renderSweeps(); renderEvals();
};
async function renderSweeps(){
  const r = await j('/api/hpo/sweeps');
  const el = document.getElementById('hp-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = r.data.length ? tbl([
    {t:'ID', f:x=>esc(x.id)},
    {t:'名称', f:x=>esc(x.name)},
    {t:'基座模型', f:x=>esc(x.base_model)},
    {t:'后端', f:x=>esc(x.backend)},
    {t:'状态', f:x=>badge(x.status)},
    {t:'trial 数', f:x=>esc((x.trials||[]).length)}
  ], r.data) : '<p class="muted">暂无 sweep（POST /api/hpo/sweeps 创建）</p>';
}
async function renderEvals(){
  const r = await j('/api/evals');
  const el = document.getElementById('ev-t');
  if(!r.ok){el.innerHTML='<p class="muted">评测未启用</p>';return;}
  const rows = r.data || [];
  el.innerHTML = rows.length ? tbl([
    {t:'ID', f:x=>esc(x.id)},
    {t:'模型', f:x=>esc(x.model)},
    {t:'状态', f:x=>badge(x.status)},
    {t:'通过率', f:x=>x.pass_rate!=null?esc((typeof x.pass_rate==='number'&&x.pass_rate<=1?(x.pass_rate*100).toFixed(1):x.pass_rate)+'%'):'-'},
    {t:'样本', f:x=>esc(x.total)},
    {t:'创建', f:x=>esc((x.created_at||'').replace('T',' '))}
  ], rows) : '<p class="muted">暂无评测</p>';
}
async function renderUsage(){
  const p = v('u-proj');
  const r = await j('/api/usage/project'+(p?'?project='+encodeURIComponent(p):''));
  const el = document.getElementById('u-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([{t:'指标',f:x=>esc(x[0])},{t:'值',f:x=>esc(x[1])}], Object.entries(r.data));
}
async function renderUsageCost(){
  const h = v('c-hours')||'0';
  const r = await j('/api/usage/cost?hours='+encodeURIComponent(h));
  const el = document.getElementById('c-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  const rows = r.data||[];
  let total = 0; rows.forEach(function(x){ total += (x.cost_usd||0); });
  el.innerHTML = tbl([
    {t:'路由', f:x=>esc(x.route)},
    {t:'上游模型', f:x=>esc(x.model)},
    {t:'请求', f:x=>esc(x.requests)},
    {t:'prompt tokens', f:x=>esc(x.prompt_tokens)},
    {t:'completion tokens', f:x=>esc(x.completion_tokens)},
    {t:'缓存 tokens', f:x=>esc(x.cached_tokens)},
    {t:'成本 $', f:x=>esc((x.cost_usd||0).toFixed(6))},
    {t:'计价', f:x=>x.priced?'已配价':'未配价'}
  ], rows) + '<p class="muted">合计 $'+total.toFixed(6)+'（prompt×输入价 + cached×缓存价 + completion×输出价，×倍率）</p>';
}
async function renderGpuHours(){
  const h = v('g-hours')||'0';
  const r = await j('/api/usage/gpuhours?hours='+encodeURIComponent(h));
  const el = document.getElementById('g-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([
    {t:'部署', f:x=>esc(x.deployment)},
    {t:'已结束 GPU·h', f:x=>esc((x.closed_gpu_hours||0).toFixed(3))},
    {t:'运行中 GPU·h', f:x=>esc((x.live_gpu_hours||0).toFixed(3))},
    {t:'合计 GPU·h', f:x=>esc((x.gpu_hours||0).toFixed(3))}
  ], r.data||[]);
}

views.trace = async function(el){
  el.innerHTML = '<h3>请求级追踪（N-5：TTFT / prefill / decode 分解）</h3>'
    + '<form onsubmit="return false;"><label>时间窗(小时)<input id="t-hours" value="1"></label>'
    + '<label>路由（空=全部）<input id="t-route"></label>'
    + '<button type="button" onclick="renderTrace()">刷新</button></form><div id="t-t"></div>'
    + '<p class="muted">数据来自网关采样（默认全量，-trace-sample 可调）；trace_id 经 X-PIME-Trace-ID 贯穿上游。</p>';
  renderTrace();
};
async function renderTrace(){
  const h = v('t-hours')||'1', route = v('t-route');
  const qs = '?summary=1&hours='+encodeURIComponent(h)+(route?'&route='+encodeURIComponent(route):'');
  const r = await j('/api/v1/trace'+qs);
  const el = document.getElementById('t-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error||'trace 未启用')+'</p>';return;}
  const d = Array.isArray(r.data) ? r.data : (r.data ? [r.data] : []);
  if(!d.length){el.innerHTML='<p class="muted">窗口内无样本（网关无流量或采样未开）</p>';return;}
  el.innerHTML = tbl([
    {t:'路由', f:s=>esc(s.route)},
    {t:'样本', f:s=>esc(s.samples)},
    {t:'TTFT P50', f:s=>esc(s.ttft_p50_ms)+'ms'},
    {t:'P95', f:s=>esc(s.ttft_p95_ms)+'ms'},
    {t:'P99', f:s=>esc(s.ttft_p99_ms)+'ms'},
    {t:'prefill P50', f:s=>esc(s.prefill_p50_ms)+'ms'},
    {t:'decode P50', f:s=>esc(s.decode_p50_ms)+'ms'},
    {t:'prefill占比', f:s=>esc(Math.round((s.prefill_share||0)*100))+'%'},
    {t:'流式占比', f:s=>esc(Math.round((s.stream_ratio||0)*100))+'%'}
  ], d);
}

views.deployments = async function(el){
  el.innerHTML = '<h3>Deployment（模型 × 副本 × 后端参数；与模型解耦）</h3>'
    + '<div id="dep-t">加载中…</div>'
    + '<h3>创建部署</h3><form onsubmit="return false;">'
    + lbl('部署名（= 网关路由名）','d-name') + lbl('模型名','d-model') + lbl('版本','d-ver')
    + lbl('引擎 (vllm/sglang/llamacpp)','d-engine') + lbl('副本数','d-replicas')
    + lbl('每副本卡数 (TP)','d-gpus') + lbl('上下文 ctx_len','d-ctx') + lbl('gpu_mem_util (0-1，可选)','d-mem')
    + '<button type="button" onclick="createDeployment()">部署</button></form>'
    + '<p class="muted">路由名 = 部署名：running 副本自动挂到网关路由（缩到 0 自动摘除）；失败副本按指数退避自动重启（默认最多 3 次）；副本由控制器每 5s 收敛一次。</p>'
    + '<h3>自动扩缩策略（C06）</h3><form onsubmit="return false;">'
    + lbl('部署名','as-name') + lbl('min_replicas','as-min') + lbl('max_replicas','as-max')
    + lbl('P99 阈值 ms（0=不判）','as-p99') + lbl('排队深度阈值（0=不判）','as-q') + lbl('KV 使用率阈值 0-1（0=不判）','as-kv')
    + lbl('缩容等待 s（默认 600）','as-down') + lbl('冷却 s（≥600）','as-cool')
    + '<button type="button" onclick="setAutoscale()">保存策略</button>'
    + '<button type="button" class="ghost" onclick="loadAutoscale()">查看</button>'
    + '<button type="button" class="ghost" onclick="delAutoscale()">删除策略</button></form>'
    + '<p class="muted">每 10s 评估：P99（近 60s 网关 TTFT P99）/ 排队数 / KV 使用率（抓取 vLLM /metrics：num_requests_waiting / num_requests_running / kv_cache_usage_perc）任一超阈值 → 扩容（步长 ≤2×，上限 max）；持续低负载（排队 0、KV 低、运行中 ≤1 且超缩容等待）→ 缩 1（冷却 ≥10min 硬性）。</p>';
  renderDeployments();
};
async function renderDeployments(){
  const r = await j('/api/deployments');
  const el = document.getElementById('dep-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  const rows = (r.data||[]).map(function(d){ d.name = d.spec.name; return d; });
  let html = tbl([
    {t:'部署', f:d=>esc(d.spec.name)},
    {t:'模型', f:d=>esc(d.spec.model+'@'+d.spec.version)},
    {t:'引擎', f:d=>esc(d.spec.engine)},
    {t:'副本', f:d=>esc(d.ready_replicas+'/'+d.desired_replicas)},
    {t:'状态', f:d=>badge(d.status)},
    {t:'说明', f:d=>esc(d.message||'-')},
    {t:'操作', f:d=>'<button class="btn" onclick="scaleDeployment(\''+esc(d.spec.name)+'\')">扩缩</button>'
      +'<button class="btn" onclick="restartDeployment(\''+esc(d.spec.name)+'\')">重启</button>'
      +'<button class="btn" onclick="delDeployment(\''+esc(d.spec.name)+'\')">删除</button>'}
  ], rows);
  html += '<h3>副本明细</h3>' + tbl([
    {t:'部署', f:x=>esc(x.deployment)},
    {t:'#', f:x=>esc(x.index)},
    {t:'节点', f:x=>esc(x.node_id)},
    {t:'GPU', f:x=>esc((x.gpu_indexes||[]).join(','))},
    {t:'端口', f:x=>esc(x.port)},
    {t:'端点', f:x=>esc(x.endpoint)},
    {t:'状态', f:x=>badge(x.status)},
    {t:'重启', f:x=>esc(x.restarts)},
    {t:'最近错误', f:x=>esc(x.last_error||'-')}
  ], rows.flatMap(d=>d.replicas||[]));
  el.innerHTML = html;
}
async function createDeployment(){
  const body = JSON.stringify({name:v('d-name'), model:v('d-model'), version:v('d-ver'),
    engine:v('d-engine')||'vllm', replicas:parseInt(v('d-replicas')||'1'),
    gpus_per_replica:parseInt(v('d-gpus')||'1'), ctx_len:parseInt(v('d-ctx')||'0'),
    gpu_mem_util:parseFloat(v('d-mem')||'0')});
  const r = await j('/api/deployments',{method:'POST',body:body});
  alert(r.ok?'已创建部署（副本由控制器拉起）':'失败: '+(r.data.error||JSON.stringify(r.data)));
  if(r.ok) load('deployments');
}
async function scaleDeployment(name){
  const n = prompt('副本数（0 = 缩到 0 停止）', '1');
  if(n===null) return;
  const r = await j('/api/deployments/'+encodeURIComponent(name)+'/scale',{method:'POST',body:JSON.stringify({replicas:parseInt(n)})});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('deployments');
}
async function restartDeployment(name){
  if(!confirm('重启部署 '+name+' 的全部副本？')) return;
  const r = await j('/api/deployments/'+encodeURIComponent(name)+'/restart',{method:'POST'});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('deployments');
}
async function delDeployment(name){
  if(!confirm('删除部署 '+name+'（停止全部副本并摘除路由）？')) return;
  const r = await j('/api/deployments/'+encodeURIComponent(name),{method:'DELETE'});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('deployments');
}

views.gateway = async function(el){
  el.innerHTML = '<h3>网关 API Key（运行期管理；SQLite 持久化，重启保留）</h3>'
    + '<div id="gk-t">加载中…</div>'
    + '<h3>新增 / 更新 Key</h3><form onsubmit="return false;">'
    + lbl('key（明文，仅提交用）','gk-key') + lbl('名称','gk-name') + lbl('项目','gk-proj')
    + lbl('RPM 限流（0=不限）','gk-rpm') + lbl('TPM 限流（0=不限）','gk-tpm')
    + lbl('并发上限（0=不限）','gk-conc') + lbl('月 token 限额（0=不限）','gk-mq')
    + '<button type="button" onclick="upsertGwKey()">保存</button></form>'
    + '<p class="muted">列表只显示脱敏 Key（前 6 后 4）；删改立即生效（在途请求不受影响）。启动参数 -gw-keys 作为种子覆盖同名 Key。</p>'
    + '<h3>LoRA 回注（adapter 名 → 基模型路由）</h3>'
    + '<div id="ga-t">加载中…</div>'
    + '<form onsubmit="return false;">' + lbl('adapter 名','ga-adapter') + lbl('基模型路由名','ga-base')
    + '<button type="button" onclick="upsertGwAdapter()">注册</button></form>'
    + '<p class="muted">请求 model=adapter 名 → 按基模型路由选 target，上游 model 保持 adapter 名（vLLM --lora-modules 语义）。</p>';
  renderGwKeys(); renderGwAdapters();
};
async function renderGwKeys(){
  const r = await j('/api/gwkeys');
  const el = document.getElementById('gk-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([
    {t:'Key', f:k=>esc(k.key_masked)},
    {t:'名称', f:k=>esc(k.name)},
    {t:'项目', f:k=>esc(k.project||'-')},
    {t:'RPM', f:k=>esc(k.rpm_limit)},
    {t:'TPM', f:k=>esc(k.tpm_limit)},
    {t:'并发', f:k=>esc(k.concurrency)},
    {t:'月 token 限额', f:k=>esc(k.monthly_token_quota)},
    {t:'操作', f:k=>'<button class="btn" onclick="delGwKey(\''+esc(k.key_id)+'\')">删除</button>'}
  ], r.data);
}
async function upsertGwKey(){
  const body = JSON.stringify({key:v('gk-key'), name:v('gk-name'), project:v('gk-proj'),
    rpm_limit:parseInt(v('gk-rpm')||'0'), tpm_limit:parseInt(v('gk-tpm')||'0'),
    concurrency:parseInt(v('gk-conc')||'0'), monthly_token_quota:parseInt(v('gk-mq')||'0')});
  const r = await j('/api/gwkeys',{method:'POST',body:body});
  alert(r.ok?'已保存（立即生效）':'失败: '+(r.data.error||JSON.stringify(r.data)));
  if(r.ok) load('gateway');
}
async function delGwKey(id){
  if(!confirm('删除该 API Key？')) return;
  const r = await j('/api/gwkeys/'+encodeURIComponent(id),{method:'DELETE'});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('gateway');
}
async function renderGwAdapters(){
  const r = await j('/api/gwadapters');
  const el = document.getElementById('ga-t');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = tbl([
    {t:'adapter 名', f:a=>esc(a.adapter)},
    {t:'基模型路由', f:a=>esc(a.base)},
    {t:'操作', f:a=>'<button class="btn" onclick="delGwAdapter(\''+esc(a.adapter)+'\')">删除</button>'}
  ], r.data);
}
async function upsertGwAdapter(){
  const r = await j('/api/gwadapters',{method:'POST',body:JSON.stringify({adapter:v('ga-adapter'), base:v('ga-base')})});
  alert(r.ok?'已注册':'失败: '+(r.data.error||JSON.stringify(r.data)));
  if(r.ok) load('gateway');
}
async function delGwAdapter(a){
  if(!confirm('删除 adapter 回注 '+a+'？')) return;
  const r = await j('/api/gwadapters/'+encodeURIComponent(a),{method:'DELETE'});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('gateway');
}

async function setAutoscale(){
  const name = v('as-name');
  if(!name){alert('请填部署名');return;}
  const body = JSON.stringify({enabled:true, min_replicas:parseInt(v('as-min')||'1'), max_replicas:parseInt(v('as-max')||'4'),
    p99_ms:parseFloat(v('as-p99')||'0'), queue_depth_high:parseInt(v('as-q')||'0'), kv_high:parseFloat(v('as-kv')||'0'),
    scale_down_after_s:parseInt(v('as-down')||'600'), cooldown_s:parseInt(v('as-cool')||'600')});
  const r = await j('/api/deployments/'+encodeURIComponent(name)+'/autoscale',{method:'POST',body:body});
  alert(r.ok?'已保存自动扩缩策略':'失败: '+(r.data.error||JSON.stringify(r.data)));
  if(r.ok) load('deployments');
}
async function loadAutoscale(){
  const name = v('as-name');
  if(!name){alert('请填部署名');return;}
  const r = await j('/api/deployments/'+encodeURIComponent(name)+'/autoscale');
  alert(r.ok ? JSON.stringify(r.data) : ('失败: '+(r.data.error||'')));
}
async function delAutoscale(){
  const name = v('as-name');
  if(!name){alert('请填部署名');return;}
  const r = await j('/api/deployments/'+encodeURIComponent(name)+'/autoscale',{method:'DELETE'});
  if(!r.ok) alert('失败: '+(r.data.error||''));
  load('deployments');
}

views.audit = async function(el){
  const r = await j('/api/audit');
  if(!r.ok){el.innerHTML='<p>'+esc(r.data.error)+'</p>';return;}
  el.innerHTML = '<h3>操作审计</h3>' + tbl([
    {t:'时间', f:a=>esc((a.ts||'').replace('T',' '))},
    {t:'Key', f:a=>esc(a.key)},
    {t:'操作', f:a=>esc(a.op)},
    {t:'明细', f:a=>esc(a.detail)}
  ], r.data);
};

// ---------- 框架 ----------
async function load(view){
  document.querySelectorAll('.tabs button').forEach(b=>b.classList.toggle('on',b.dataset.v===view));
  const el = document.getElementById('view');
  el.innerHTML = '加载中…';
  try{ await views[view](el); }catch(e){ el.innerHTML = '<p>'+esc(e.message||e)+'</p>'; }
}
document.querySelectorAll('.tabs button').forEach(b=>b.onclick=()=>load(b.dataset.v));
// 角色 → 可见 tab（与后端 RBAC 同口径：users/billing 写操作仅 admin；读仍可，tab 仅对 admin 展示）
function applyRole(role){
  const r = role || 'admin';
  document.querySelectorAll('.tabs button').forEach(function(b){
    const adminOnly = (b.dataset.v==='users' || b.dataset.v==='billing');
    const devOnly = (b.dataset.v==='deployments');
    b.style.display = ((adminOnly && r!=='admin') || (devOnly && r==='viewer')) ? 'none' : '';
  });
  document.getElementById('who-key').textContent = (localStorage.getItem('pime-user')||'已登录') + (role ? ' · '+role : '');
}
if(!key){showLogin();}else{document.body.classList.remove('loggedout');applyRole(localStorage.getItem('pime-role')||'admin');load('nodes');}
function showLogin(){document.body.classList.add('loggedout');document.getElementById('login').style.display='flex';}
async function doLogin(){
  const u = document.getElementById('login-user').value.trim();
  const p = document.getElementById('login-pw').value;
  if(!p){document.getElementById('login-err').textContent='请输入密码';return;}
  const r = await fetch('/api/auth',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({user:u,secret:p})});
  let d = {}; try{ d = await r.json(); }catch(e){}
  if(r.ok && d.session){
    key = d.session;
    localStorage.setItem('ai-stack-admin-key', key);
    localStorage.setItem('pime-role', d.role||'viewer');
    localStorage.setItem('pime-user', d.display_name||d.subject||'已登录');
    document.getElementById('login').style.display='none';
    document.body.classList.remove('loggedout');
    document.getElementById('login-err').textContent='';
    applyRole(d.role||'viewer');
    load('nodes');
  }else{
    document.getElementById('login-err').textContent = d.error || '用户名或密码错误';
  }
}
function logout(){
  key='';localStorage.removeItem('ai-stack-admin-key');
  localStorage.removeItem('pime-role');localStorage.removeItem('pime-user');
  showLogin();
}
</script></body></html>`
