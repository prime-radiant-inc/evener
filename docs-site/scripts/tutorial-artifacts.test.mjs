import test from 'node:test';
import assert from 'node:assert/strict';
import { writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { candidateFixture, required } from './tours/artifact-test-support.mjs';
import * as artifacts from './tours/artifacts.mjs';
import { checkTutorialAssets } from './check.mjs';

async function fixture(t) {
 const {base,repo,root,manifest,save,git} = await candidateFixture(t, required);
 const rows = manifest.rows;
 const publication={assets:['docs/assets/tutorials/manifest.json',...rows.flatMap(r=>[r.file,...(r.text?[r.text.file]:[])].map(p=>'docs/assets/tutorials/'+p))]};
 return {base,repo,root,manifest,save,publication,git};
}

test('publication accepts historical provenance but current candidates reject source drift',async t=>{
 const f=await fixture(t);
 f.git('-c','user.name=Test','-c','user.email=test@example.invalid','commit','--allow-empty','-qm','later unrelated commit');
 await assert.rejects(artifacts.validateCandidate(f.root,required,{sourceRoot:f.repo}),{code:'stale-source'});
 const {manifest:m,current}=await checkTutorialAssets({root:f.repo,assetRoot:f.root,publication:f.publication});
 assert.equal(m.sourceRevision,f.manifest.sourceRevision); assert.equal(m.sourceTreeDigest,f.manifest.sourceTreeDigest); assert.equal(m.rows.length,24);
 assert.equal(typeof current,'boolean','provenance is reported to the caller, not warned');
 await writeFile(join(f.repo,'go.mod'),'module later\n');
 await assert.rejects(artifacts.validateCandidate(f.root,required,{sourceRoot:f.repo}),{code:'stale-source'});
 const later=await checkTutorialAssets({root:f.repo,assetRoot:f.root,publication:f.publication});
 assert.equal(later.current,false,'a capture from an older tree reports stale without failing');
});
test('publication distinguishes revision drift from relevant source drift',async t=>{
 const f=await fixture(t);
 f.git('-c','user.name=Test','-c','user.email=test@example.invalid','commit','--allow-empty','-qm','unrelated');
 const unrelated=await checkTutorialAssets({root:f.repo,assetRoot:f.root,publication:f.publication});
 assert.equal(unrelated.current,false);
 assert.equal(unrelated.sourceCurrent,true);
 await writeFile(join(f.repo,'go.mod'),'module changed\n');
 const changed=await checkTutorialAssets({root:f.repo,assetRoot:f.root,publication:f.publication});
 assert.equal(changed.sourceCurrent,false);
});
// The validator's own rules are in tours/artifacts.test.mjs.
test('publication refuses a candidate the validator refuses',async t=>{
 const f=await fixture(t);f.manifest.rows[0].assertions[0].passed=false;await f.save();
 await assert.rejects(checkTutorialAssets({root:f.repo,assetRoot:f.root,publication:f.publication}),{code:'failed-evidence'});
});
const mutations={
 'unlisted image':f=>f.publication.assets.splice(1,1),
 'unlisted manifest':f=>f.publication.assets.shift(),
 'unlisted text':f=>f.publication.assets.splice(2,1),
};
for(const [name,mutate] of Object.entries(mutations))test(`publication rejects ${name}`,async t=>{
 const f=await fixture(t);mutate(f);
 await assert.rejects(checkTutorialAssets({root:f.repo,assetRoot:f.root,publication:f.publication}));
});
