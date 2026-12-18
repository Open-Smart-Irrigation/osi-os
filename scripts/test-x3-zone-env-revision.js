#!/usr/bin/env node
'use strict';
const assert=require('node:assert/strict'),fs=require('node:fs'),path=require('node:path'),{spawnSync}=require('node:child_process');
const {execute,LEGACY,PROFILES,share}=require('./lib/x3-zone-env-harness');
const {adaptNode,applyTo,body}=require('./x3-zone-env-adapters');
const {compare,assertFrozenInput,assertOriginalBlobs}=require('./lib/x3-parity-contract');
const {assertCase,cases}=require('./lib/x3-zone-env-extra-cases');
const {expectColumnReads,faultAfterColumnReads,ALTERS,READS}=require('./lib/x3-zone-env-column-reads');
async function main() {
 assertOriginalBlobs();
 const candidate=LEGACY.map(n=>({...n}));candidate[0].func+='\n';
 assert.throws(()=>assertFrozenInput(candidate),/capture requires/);
 const capture=spawnSync(process.execPath,['scripts/test-x3-zone-env-parity.js','--capture'],{encoding:'utf8'});
 assert.equal(capture.status,1);assert.match(capture.stderr,/immutable|capture requires/);assertOriginalBlobs();
 const {countSilentCatchesInFlow}=require('./verify-no-new-silent-catch');
 for(const profile of PROFILES) {
  const root=path.join(share(profile),'node-red/osi-zone-env');
  assert.equal(countSilentCatchesInFlow([{type:'function',func:fs.readFileSync(path.join(root,'http-facade.js'),'utf8')}]).silentCatchCount,0,'no silent module catches');
  const flows=JSON.parse(fs.readFileSync(path.join(share(profile),'flows.json')));
  const baseline=JSON.parse(fs.readFileSync(path.join(__dirname,'fixtures/silent-catch-baseline.json'))).profiles[profile].silentCatchCount;
  const swapped=LEGACY.every(old=>flows.find(n=>n.id===old.id).func===body(old.id));
  const removed=countSilentCatchesInFlow(LEGACY).silentCatchCount;
  assert.equal(countSilentCatchesInFlow(applyTo(flows)).silentCatchCount,baseline-(swapped?0:removed),'candidate silent-catch recount');
  for(const id of ['zone-env-fn','get-actuations-query']) {
   const source=LEGACY.find(n=>n.id===id),c={node:id};
   const before=await execute(profile,source,c),after=await execute(profile,adaptNode(source),c);
   compare(expectColumnReads(before,c),after,id+' all legacy effects');
   const ddl=result=>result.trace.filter(t=>t.kind==='run'&&/^(?:ALTER TABLE|CREATE TABLE|CREATE INDEX)/.test(t.sql)).map(t=>t.sql);
   assert.equal(ddl(before).length,id==='zone-env-fn'?16:1,'reviewed compatibility DDL scope');
   assert.deepEqual(ddl(after),ddl(before).slice(id==='zone-env-fn'?ALTERS.length:0),'remaining compatibility DDL order and SQL are unchanged');
   assert.ok(after.diagnostics.every(d=>!String(d.value).startsWith('zone-env compatibility')),'a current database raises no compatibility diagnostics');
  }
  // Missing-column path against the legacy node: all ten ALTERs, each failing in turn.
  for(let ordinal=1;ordinal<=ALTERS.length;ordinal++) {
   const source=LEGACY.find(n=>n.id==='zone-env-fn'),c={node:source.id,extended:true,legacySchema:true,faultSql:ordinal};
   const before=await execute(profile,source,c),after=await execute(profile,adaptNode(source),faultAfterColumnReads(c));
   compare(expectColumnReads(before,c),after,'missing column, failed '+ALTERS[ordinal-1]);
   assert.deepEqual(after.branches.sqlErrors.filter(e=>e.message==='fixture SQL failure').map(e=>e.sql),[ALTERS[ordinal-1]],'the fault reaches the same ALTER');
   assert.deepEqual(after.diagnostics.filter(d=>String(d.value).startsWith('zone-env compatibility')).map(d=>d.value),
    ['zone-env compatibility DDL failed: '+ALTERS[ordinal-1]+': fixture SQL failure']);
  }
  // Negative controls: the stated expectation rejects any other statement list.
  for(const legacySchema of [false,true]) {
   const source=LEGACY.find(n=>n.id==='zone-env-fn'),c={node:source.id,extended:true,legacySchema};
   const expected=expectColumnReads(await execute(profile,source,c),c),after=await execute(profile,adaptNode(source),c);
   const at=after.trace.findIndex(t=>t.sql===READS[0]);
   assert.ok(at>=0);
   compare(expected,after,'unmutated trace');
   const mutations={
    'reads swapped':trace=>trace.splice(at,2,trace[at+1],trace[at]),
    'read missing':trace=>trace.splice(at,1),
    'read repeated':trace=>trace.splice(at,0,trace[at]),
    'ALTER added':trace=>trace.splice(at+2,0,{kind:'run',sql:ALTERS[9],params:[]}),
    ...(legacySchema?{'needed ALTER missing':trace=>trace.splice(at+2,1)}:{}),
   };
   for(const [name,mutate] of Object.entries(mutations)) {
    const trace=[...after.trace];mutate(trace);
    assert.throws(()=>compare(expected,{...after,trace},name),{code:'ERR_ASSERTION'},name);
   }
  }
  for(const [options,prefix] of [[{closeError:true},'zone-env error-path close failed:']]) {
   const source=LEGACY.find(n=>n.id==='zone-env-fn'),c={node:source.id,...options};
   const before=await execute(profile,source,c),after=await execute(profile,adaptNode(source),c);
   compare(expectColumnReads(before,c),after,prefix);assert.ok(after.diagnostics.some(d=>String(d.value).startsWith(prefix)),prefix);
  }
  const transport=cases.find(c=>c.name==='extra/http-transport');
  const source=LEGACY.find(n=>n.id===transport.node);
  const mutated={...source,func:source.func.replace("? httpsLib : httpLib", "? httpLib : httpsLib")};
  assert.notEqual(mutated.func,source.func);
  const wrong=await execute(profile,mutated,transport);
  assert.throws(()=>assertCase(transport,wrong),/transport chosen by URL/);
 }
 console.log('X3 revision guards: PASS (immutable capture, DDL scope/order, diagnostics and transport negative control)');
}
main().catch(error=>{console.error(error);process.exitCode=1;});
