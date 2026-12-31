// The values of a call on the approval card: open and above the agent's words
// for a protected tool, never cut without a sign, and with every character
// that a person could take for another one marked and written out.
const {test}=require('node:test');
const assert=require('node:assert/strict');
const fs=require('node:fs');
const vm=require('node:vm');
const path=require('node:path');
const source=fs.readFileSync(path.join(__dirname,'../web/dashboard/app.js'),'utf8');
const settings=fs.readFileSync(path.join(__dirname,'../web/dashboard/settings.js'),'utf8');

function harness(storage={}) {
  const context=vm.createContext({URLSearchParams,console,crypto:require('node:crypto').webcrypto,window:{location:{origin:'https://stage.example'},addEventListener(){}},document:{addEventListener(){},getElementById:()=>null,querySelector:()=>null},navigator:{},sessionStorage:storage,localStorage:{getItem:()=>null},setTimeout:()=>0,clearTimeout(){},setInterval:()=>0});
  Object.defineProperties(storage,{getItem:{value:key=>storage[key]||null,configurable:true},setItem:{value:(key,value)=>{storage[key]=value;},configurable:true},removeItem:{value:key=>{delete storage[key];},configurable:true}});
  vm.runInContext(settings,context);
  vm.runInContext(source.slice(0,source.lastIndexOf('(async () => {')),context);
  vm.runInContext(`el=(tag,attrs={},...children)=>({tag,attrs,children:children.flat(Infinity).filter(x=>x!=null&&x!==false)});render=()=>{};ibRegion=()=>{};toast=()=>{};staleNote=()=>{};loadInboxDetail=async()=>{};loadInbox=()=>{};state.user={id:'owner',role:'admin'};state.inbox.detail={grants:[]};`,context);
  return {context,run:code=>vm.runInContext(code,context)};
}
function nodes(n,match){if(Array.isArray(n))return n.flatMap(c=>nodes(c,match));return typeof n==='object'&&n?[...(match(n)?[n]:[]),...(n.children||[]).flatMap(c=>nodes(c,match))]:[];}
// text joins without a space, so a marked character stays inside its word.
function text(n){return typeof n==='object'&&n?(n.children||[]).map(text).join(''):String(n==null?'':n);}
const ofClass=(n,name)=>nodes(n,x=>String((x.attrs||{}).class||'').split(' ').includes(name));
const value=(name,text,kind='exact')=>({param:name.split(/[.[]/)[0],name,kind,text});

const AGENT_SUMMARY='Give ada@example.com the viewer role.';
function item(params,view,extra={}) {
  return {id:'rq_values',agent_name:'Agent',kind:'access',status:'pending',revision:1,expires_at:Date.now()+86400000,ttl_seconds:1800,
    tools:[{call_id:'c1',tool:'people.set_role',required:true,summary:AGENT_SUMMARY,target:'ada@example.com',expected_effects:'One role changes.',params,flags:[]}],call_views:[view],...extra};
}
function card(req,before='') {
  const h=harness();h.context.req=req;
  h.run('state.inbox.detail.request=req;'+before);
  return h.run('ibDecideEl(req,state.inbox.detail.grants)');
}
const whole=(n)=>JSON.stringify(n,(k,v)=>typeof v==='function'?undefined:v);

test('a call to a protected tool shows its values open, above the agent\'s words',()=>{
  const long='"'+'x'.repeat(5000)+'"';
  const values=[value('email','"ada@example.com"'),value('notes["a b"][0]',long),...Array.from({length:60},(_,i)=>value('list['+i+']',String(i)))];
  const tree=card(item({email:{eq:'ada@example.com'}},{protected:'ask',values}));
  const [block]=ofClass(tree,'ib-values');
  assert.ok(block,'the values are open without a click');
  assert.match(text(block),/Protected tool: only a person’s own decision lets this call run/);
  assert.deepEqual(ofClass(block,'ib-valt').map(text),values.map(v=>v.text),'every value, on its own line, uncut');
  assert.match(text(ofClass(block,'ib-valn')[1]),/^notes\["a b"\]\[0\]/);
  assert.equal(ofClass(block,'ib-warn').length,0);
  const all=whole(tree);
  assert.ok(all.indexOf('ib-values')<all.indexOf('What the agent says')&&all.indexOf('What the agent says')<all.indexOf(AGENT_SUMMARY),'toolyard first, then the agent');
});

test('a look-alike letter is marked and written out',()=>{
  const tree=card(item({email:{eq:'\u0430da@example.com'}},{protected:'human',values:[value('email','"\u0430da@example.com"')]}));
  const [block]=ofClass(tree,'ib-values');
  const marks=nodes(block,n=>n.tag==='mark');
  assert.deepEqual(marks.map(text),['\u0430']);
  assert.equal(marks[0].attrs.title,'\\u0430');
  assert.deepEqual(ofClass(block,'ib-valt').map(text),['"\u0430da@example.com"','"\\u0430da@example.com"']);
  assert.match(text(block),/a marked one can look like another letter/);
});

test('a character that cannot be seen is shown as its code',()=>{
  for(const [ch,code] of [['\u200b','\\u200b'],['\u202e','\\u202e'],['\u00a0','\\u00a0'],['\ufeff','\\ufeff'],['\u007f','\\u007f'],['\u{e0041}','\\udb40\\udc41']]){
    const tree=card(item({email:{eq:'a'}},{protected:'ask',values:[value('email','"ada'+ch+'@example.com"')]}));
    const [block]=ofClass(tree,'ib-values');
    assert.deepEqual(nodes(block,n=>n.tag==='mark').map(text),[code]);
    assert.ok(!text(block).includes(ch),code+' must not reach the page as it is');
  }
});

test('a control character has a warning; a quote and a backslash have none',()=>{
  const warnings=(json)=>ofClass(card(item({v:{eq:'x'}},{protected:'ask',values:[value('v',json)]})),'ib-warn').map(text);
  assert.match(warnings(JSON.stringify('one\ntwo'))[0],/line break or another control character/);
  assert.match(warnings(JSON.stringify('\u0007'))[0],/control character/);
  assert.deepEqual(warnings(JSON.stringify('a "b" \\n c')),[]);
});

test('a call with pinned parameters is cut only with a sign',()=>{
  const values=[value('body','"'+'x'.repeat(998)+'"'),...Array.from({length:35},(_,i)=>value('list['+i+']',String(i)))];
  const [block]=ofClass(card(item({body:{eq:'x'}},{values})),'ib-values');
  assert.match(text(block),/The exact values this approval covers/);
  assert.equal(ofClass(block,'ib-valn').length,30);
  assert.equal(text(ofClass(block,'ib-valt')[0]).length,400);
  assert.deepEqual(ofClass(block,'ib-warn').map(text),['… cut here: 600 more characters. “Parameters” shows them all.','… 6 more values are not shown here. “Parameters” shows them all.']);
});

test('a tool that toolyard does not have now is shown whole and says so',()=>{
  const [block]=ofClass(card(item({body:{eq:'x'}},{not_in_catalog:true,values:[value('body','"'+'x'.repeat(998)+'"')]})),'ib-values');
  assert.match(text(block),/cannot tell whether it is protected/);
  assert.equal(text(ofClass(block,'ib-valt')[0]).length,1000);
});

test('bounds, and a call with no parameters, are said in words',()=>{
  const [bounds]=ofClass(card(item({replicas:{gte:1,lte:3}},{protected:'ask',values:[value('replicas','1','at_least'),value('replicas','3','at_most')]})),'ib-values');
  assert.deepEqual(ofClass(bounds,'ib-valn').map(text),['replicas At least','replicas At most']);
  const [none]=ofClass(card(item({},{protected:'human',values:[]})),'ib-values');
  assert.match(text(none),/The call has no parameters/);
});

test('the values follow what the owner narrowed on the card',()=>{
  const req=item({service:{in:['web','docs']},env:{eq:'test'}},{protected:'ask',values:[value('env','"test"'),value('service','"web"','one_of'),value('service','"docs"','one_of')]});
  const [block]=ofClass(card(req,`ibAccessDraft(req).narrow={0:{service:{eq:'docs'}}};`),'ib-values');
  assert.deepEqual(ofClass(block,'ib-valt').map(text),['"test"','"docs"']);
});

// Names that every plain object inherits a value for.
const INHERITED=['constructor','toString','__proto__'];

test('a parameter with an inherited name counts as narrowed only when the owner narrowed it',()=>{
  const all={in:['web','docs']},params=JSON.parse('{'+INHERITED.map(p=>JSON.stringify(p)+':'+JSON.stringify(all)).join(',')+'}');
  const values=INHERITED.flatMap(p=>all.in.map((v,i)=>({param:p,name:p,kind:'one_of',text:JSON.stringify(v),choice:i+1})));
  const req=item(params,{protected:'ask',values});
  const open="state.inbox.openParams={'rq_values:c1':true};";
  const shows=(tree)=>ofClass(ofClass(tree,'ib-values')[0],'ib-valt').map(text);

  const before=card(req,open);
  assert.deepEqual(shows(before),values.map(v=>v.text),'no value is lost');
  assert.equal(ofClass(before,'narrowed').length,0);
  assert.equal(ofClass(before,'ib-was').length,0,'the parameters say nothing of a narrowing');
  const settled=card(item(params,{protected:'ask',values},{status:'approved',tools:[{...req.tools[0],decision:'allowed',requested_params:{other:all}}]}),open);
  assert.equal(ofClass(settled,'ib-was').length,0);

  for(const p of INHERITED){
    const h=harness();h.context.req=req;h.context.param=p;
    h.run("state.inbox.detail.request=req;"+open+"ibAccessDraft(req);ibSetNarrow(req,0,param,{eq:'docs'})");
    // Also after a reload, when the draft comes back as JSON.
    h.run('ibAccessDrafts.clear()');
    const tree=h.run('ibDecideEl(req,[])');
    assert.deepEqual(shows(tree),INHERITED.flatMap(q=>q===p?['"docs"']:['"web"','"docs"']),p);
    assert.equal(ofClass(tree,'narrowed').length,1);
    assert.equal(ofClass(tree,'ib-was').length,1);
    assert.equal(h.run('JSON.stringify(ibApproveBody(req,[true]).params)'),'{"0":{'+JSON.stringify(p)+':{"eq":"docs"}}}');
    h.run('ibSetNarrow(req,0,param,null)');
    assert.deepEqual(shows(h.run('ibDecideEl(req,[])')),values.map(v=>v.text),p+' after a reset');
  }
});

test('each value inside a choice has its own line, before and after a narrowing',()=>{
  const slow={mode:'slow',regions:['eu',{'a b':1}],off:{}},fast={mode:'fast'};
  const line=(name,text,choice)=>({param:'plan',name,kind:choice?'one_of':'exact',text,...(choice?{choice}:{})});
  const inside=(choice)=>[line('plan.mode','"slow"',choice),line('plan.off','{}',choice),line('plan.regions[0]','"eu"',choice),line('plan.regions[1]["a b"]','1',choice)];
  const req=item({plan:{in:['none',slow,fast]}},{protected:'ask',values:[line('plan','"none"',1),...inside(2),line('plan.mode','"fast"',3)]});
  const shows=(before)=>{const [b]=ofClass(card(req,before),'ib-values');const texts=ofClass(b,'ib-valt').map(text);return ofClass(b,'ib-valn').map((n,i)=>text(n)+' = '+texts[i]);};
  const nested=(label)=>['plan.mode '+label+' = "slow"','plan.off '+label+' = {}','plan.regions[0] '+label+' = "eu"','plan.regions[1]["a b"] '+label+' = 1'];
  assert.deepEqual(shows(''),['plan One of · choice 1 = "none"',...nested('One of · choice 2'),'plan.mode One of · choice 3 = "fast"']);
  assert.deepEqual(shows('ibAccessDraft(req).narrow={0:{plan:{in:'+JSON.stringify([slow,fast])+'}}};'),[...nested('One of · choice 1'),'plan.mode One of · choice 2 = "fast"']);
  assert.deepEqual(shows('ibAccessDraft(req).narrow={0:{plan:{eq:'+JSON.stringify(slow)+'}}};'),nested(''));
});

test('names that differ only in their white space stay apart, before and after a narrowing',()=>{
  const plan={'a b':1,'a  b':2,'a   b ':3},names=['plan["a   b "]','plan["a  b"]','plan["a b"]'];
  const line=(name,text,choice)=>({param:'plan',name,kind:'one_of',text,choice});
  const req=item({plan:{in:['none',plan]},'x  y':{eq:'p  q'},'x y':{eq:'p q'}},{protected:'ask',values:[line('plan','"none"',1),...names.map((n,i)=>line(n,String(3-i),2)),value('x  y','"p  q"'),value('x y','"p q"')]},{});
  const tool=req.tools[0];tool.target='release  one';tool.expected_effects='';
  const open="state.inbox.openParams={'rq_values:c1':true};";
  const shown=(tree)=>ofClass(ofClass(tree,'ib-values')[0],'ib-valn').map(text);
  const before=card(req,open),after=card(req,open+'ibAccessDraft(req).narrow={0:{plan:{eq:'+JSON.stringify(plan)+'}}};');
  assert.deepEqual(shown(before),['plan One of · choice 1',...names.map(n=>n+' One of · choice 2'),'x  y ','x y ']);
  assert.deepEqual(shown(after),[...names.map(n=>n+' '),'x  y ','x y ']);
  for(const tree of [before,after]){
    const [params]=ofClass(tree,'ib-params');
    assert.deepEqual(nodes(params,n=>n.tag==='tr').map(row=>text(row.children[0])),['plan','x  y','x y']);
    assert.match(text(params),/p  qExact/);
    assert.deepEqual(nodes(ofClass(tree,'ib-trow')[0],n=>n.tag==='dd').map(text),['release  one']);
    // What keeps its white space must have none that is only layout.
    const kept=[...ofClass(tree,'ib-valt'),...ofClass(tree,'ib-was'),...nodes(tree,n=>n.tag==='td'||n.tag==='dd')];
    for(const n of kept) assert.ok(!/^\s|\n/.test(text(n)),'stray white space in '+JSON.stringify(text(n)));
  }
  assert.deepEqual(ofClass(after,'ib-was').map(text),['was one of '+JSON.stringify(['none',plan])]);
});

test('the page shows that white space',()=>{
  const css=fs.readFileSync(path.join(__dirname,'../web/dashboard/style.css'),'utf8').replace(/\/\*[^]*?\*\//g,'');
  const rules=[...css.matchAll(/([^{}]+)\{([^{}]*)\}/g)].map(([,selectors,body])=>({selectors:selectors.split(',').map(s=>s.trim()),space:(body.match(/white-space:\s*([a-z-]+)/)||[])[1]})).filter(r=>r.space);
  for(const target of ['.ib-valn','.ib-valt','.ib-params td','.ib-facts dd','.ib-tsum','.ib-flagwhy','.ib-tycard p']){
    const set=rules.filter(r=>r.selectors.some(s=>s===target||s.startsWith(target+':')));
    assert.deepEqual(set.map(r=>r.space),['pre-wrap'],target);
  }
});

test('any other call looks as before',()=>{
  for(const extra of [{},{call_views:undefined}]){
    const tree=card(item({email:{prefix:'ada'}},null,extra));
    assert.equal(ofClass(tree,'ib-values').length,0);
    assert.ok(!text(tree).includes('What the agent says'));
    assert.ok(text(tree).includes(AGENT_SUMMARY));
    assert.ok(nodes(tree,n=>n.tag==='button').some(b=>/Parameters/.test(text(b))));
  }
});
