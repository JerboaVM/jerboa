"""Contract tests for release ownership without third-party YAML dependencies."""
import hashlib,importlib.util,json,os,re,subprocess,sys,tempfile,unittest
from pathlib import Path
ROOT=Path(__file__).resolve().parents[2]
class WorkflowContracts(unittest.TestCase):
 def test_only_promoter_advances_stable(self):
  workflows=ROOT/'.github/workflows'
  # The main CI and builder must not contain upload commands or invoke promote.
  for name in ['main.yml','validate.yml','release.yml']:
   text=(workflows/name).read_text()
   self.assertNotIn('candidate.py promote',text)
   self.assertNotIn('aws s3 cp',text)
   self.assertNotIn('publish-packages:',text)
  self.assertIn('cancel-in-progress: false',(workflows/'promote.yml').read_text())
  self.assertIn('environment: release',(workflows/'promote.yml').read_text())
 def test_release_inputs_have_no_stale_defaults(self):
  text=(ROOT/'.github/workflows/release.yml').read_text()
  inputs=text.split('    inputs:\n',1)[1].split('\npermissions:',1)[0]
  # The inputs a release is dispatched with have no default to go stale.
  self.assertNotIn('default:',inputs)
  # The runtime a release ships is the one its commit pins in spark.lock and
  # rust-kernel.lock, not a dispatch input that could name another.
  self.assertNotIn('runtime_sha:',inputs)
  self.assertIn('runtime_sha: ${{ steps.lock.outputs.runtime_sha }}',text.split('  validate:\n',1)[0])
 def test_self_hosted_jobs_never_run_fork_code(self):
  workflows=ROOT/'.github/workflows'
  fork="github.event.pull_request.head.repo.full_name == github.repository"
  for path in sorted(workflows.glob('*.yml')):
   text=path.read_text()
   triggers=text.split('jobs:',1)[0]
   self.assertNotIn('pull_request_target',triggers)
   for job in re.split(r'\n  (?=[\w-]+:\n)',text.split('\njobs:\n',1)[1]):
    if 'self-hosted' not in job:continue
    with self.subTest(workflow=path.name,job=job.split(':',1)[0]):
     # Jobs that pull requests can reach are gated on the kvm environment
     # and on the pull request's branch living in this repository.
     if 'pull_request' in triggers or 'workflow_call' in triggers:
      self.assertIn('environment: kvm',job)
      self.assertIn(fork,job)
 def test_windows_runner_runs_only_reviewed_code(self):
  # The WHP machine is a self-hosted runner of the organisation, shared with
  # Spark. Only jobs of windows-e2e.yml and release.yml reach it, neither runs
  # for a pull request (whatever repository its branch is in), and each of its
  # jobs ends leftover processes. A release candidate waits for approval in the
  # whp environment; main's own runs do not, in whp-main, which takes only main.
  workflows=ROOT/'.github/workflows'
  users=[]
  for path in sorted(workflows.glob('*.yml')):
   text=path.read_text()
   triggers=text.split('\njobs:\n',1)[0]
   for job in re.split(r'\n  (?=[\w-]+:\n)',text.split('\njobs:\n',1)[1]):
    if re.search(r'\n    - whp\n|, whp\]',job):
     users.append(path.name)
     self.assertIn('environment: %s\n'%('whp-main' if path.name=='windows-e2e.yml' else 'whp'),job)
     self.assertIn("- name: End what the tests left running\n      if: always()\n",job)
     self.assertIn('scripts/release/whp-runner-guard.ps1',job)
     for trigger in ['pull_request','workflow_call','workflow_run','issue_comment']:
      self.assertNotIn(trigger,triggers,path.name)
  self.assertEqual(set(users),{'windows-e2e.yml','release.yml'})
  text=(workflows/'windows-e2e.yml').read_text()
  triggers=text.split('\njobs:\n',1)[0]
  self.assertIn("'on':\n  push:\n    branches:\n    - main\n  schedule:\n",triggers)
  self.assertIn('cancel-in-progress: false',triggers)
  # The dispatch input reaches the script through the environment only.
  self.assertEqual(text.count('${{ inputs.'),1)
  self.assertIn('        RUN: ${{ inputs.run }}\n',text)
 def test_arm64_kvm_runner_runs_only_reviewed_code(self):
  # The Linux ARM64 KVM runner (Raspberry Pi) runs only reviewed main code
  # (linux-arm64-e2e.yml and release.yml), never pull requests, verifies
  # its guard hook, avoids Docker, and ends leftover processes on exit. A
  # release candidate waits for approval in the kvm environment; main's own
  # runs do not, in kvm-main, which takes only main.
  workflows=ROOT/'.github/workflows'
  users=[]
  for path in sorted(workflows.glob('*.yml')):
   text=path.read_text()
   triggers=text.split('\njobs:\n',1)[0]
   for job in re.split(r'\n  (?=[\w-]+:\n)',text.split('\njobs:\n',1)[1]):
    if re.search(r'\n    - kvm-arm64\n|, kvm-arm64\]',job):
     users.append(path.name)
     self.assertIn('environment: %s\n'%('kvm-main' if path.name=='linux-arm64-e2e.yml' else 'kvm'),job)
     self.assertIn('scripts/release/kvm-runner-guard-arm64.py check-installed',job)
     self.assertIn("JERBOA_VERIFY_NO_DOCKER: '1'",job)
     self.assertIn("- name: End what the tests left running\n      if: always()\n",job)
     for trigger in ['pull_request','workflow_call','workflow_run','issue_comment']:
      self.assertNotIn(trigger,triggers,path.name)
  self.assertEqual(set(users),{'linux-arm64-e2e.yml','release.yml'})
  text=(workflows/'linux-arm64-e2e.yml').read_text()
  triggers=text.split('\njobs:\n',1)[0]
  self.assertIn("'on':\n  push:\n    branches:\n    - main\n  schedule:\n",triggers)
  self.assertIn('cancel-in-progress: false',triggers)
 def test_only_mains_own_runs_go_without_approval(self):
  # whp-main and kvm-main have no reviewer: nothing else may name them.
  users={path.name:re.findall(r'\b(?:whp|kvm)-main\b',path.read_text().split('\njobs:\n',1)[1])
   for path in (ROOT/'.github/workflows').glob('*.yml')}
  self.assertEqual({k:v for k,v in users.items() if v},
   {'windows-e2e.yml':['whp-main'],'linux-arm64-e2e.yml':['kvm-main']})
 def test_scope_handles_docs_and_the_kernel_pin(self):
  spec=importlib.util.spec_from_file_location('scope',Path(__file__).with_name('ci-select.py'))
  scope=importlib.util.module_from_spec(spec);spec.loader.exec_module(scope)
  self.assertEqual(scope.classify(['docs/foo.md']),(False,False))
  self.assertEqual(scope.classify(['internal/api/client.go']),(True,False))
  self.assertEqual(scope.classify(['rust-kernel.lock']),(True,True))
  self.assertEqual(scope.classify(['tests/integration/package_pipeline_test.go']),(True,True))
  self.assertEqual(scope.classify(['tests/e2e/build_test.go']),(True,True))
  # What the end-to-end suite covers runs it before the merge.
  for path in ['cmd/jerboa/run.go','cmd/jerboad/main.go','internal/vm/firecracker.go','internal/network/native_switch.go','internal/builder/sandbox.go']:
   self.assertEqual(scope.classify([path]),(True,True),path)
  self.assertEqual(scope.classify(['.github/workflows/release.yml']),(True,True))
  self.assertEqual(scope.classify(['scripts/install.sh']),(True,True))
 def test_pull_requests_that_change_the_runner_rules_skip_kvm_jobs(self):
  # The KVM runner's hook refuses the jobs of a pull request that changes
  # the workflow files or the runner guards; such a pull request skips its
  # KVM job instead of failing it, and main runs it after the merge.
  spec=importlib.util.spec_from_file_location('scope',Path(__file__).with_name('ci-select.py'))
  scope=importlib.util.module_from_spec(spec);spec.loader.exec_module(scope)
  for paths,touches in [(['.github/workflows/validate.yml'],True),(['scripts/release/kvm-runner-guard.py'],True),
                        (['scripts/release/whp-runner-guard.ps1'],True),(['internal/vm/x.go'],False),
                        (['.github/actions/a/action.yml','scripts/release/candidate.py'],False)]:
   self.assertEqual(scope.touches_runner_paths(paths),touches,paths)
  source=(ROOT/'scripts/release/ci-select.py').read_text()
  self.assertIn("if event in ('push','workflow_dispatch'):full,kvm=True,True",source)
  self.assertIn("enabled,full,kvm=True,True,True",source)
  main=(ROOT/'.github/workflows/main.yml').read_text()
  self.assertIn("      kvm: ${{ steps.select.outputs.kvm }}\n",main)
  self.assertIn("      kvm: ${{ needs.changes.outputs.kvm != 'false' }}\n",main)
  validate=(ROOT/'.github/workflows/validate.yml').read_text()
  self.assertIn('      kvm:\n        type: boolean\n        default: true\n',validate.split('\njobs:\n',1)[0])
  e2e=validate.split('  e2e-tests:',1)[1].split('  release-tests:',1)[0]
  self.assertIn('    if: inputs.full && inputs.kvm && ',e2e)
 def test_validation_result_lets_the_kvm_job_be_skipped_only_when_not_required(self):
  # The gate the required check waits for: the KVM job may be skipped when
  # the run is not full, or when the pull request changes the runner rules
  # (kvm false); every other job, and the KVM job of a full run, must pass.
  validate=(ROOT/'.github/workflows/validate.yml').read_text()
  result=validate.split('\n  result:\n',1)[1]
  script=result.split("python3 - <<'CHECK'\n",1)[1].split('\n        CHECK\n',1)[0]
  script='\n'.join(l[8:] for l in script.split('\n'))
  self.assertIn('        KVM: ${{ inputs.kvm }}\n',result)
  self.assertIn('        FULL: ${{ inputs.full }}\n',result)
  def gate(full,kvm,e2e,other='success'):
   jobs={'lint':{'result':other},'unit-tests':{'result':'success'},'e2e-tests':{'result':e2e}}
   env={'JOBS':json.dumps(jobs),'FULL':full,'KVM':kvm,'FORK':'false','PATH':os.environ.get('PATH','')}
   return subprocess.run([sys.executable,'-c',script],env=env,capture_output=True,text=True).returncode
  for full,kvm,e2e,ok in [('true','true','success',True),('true','true','skipped',False),('true','true','failure',False),
                          ('true','false','skipped',True),('true','false','success',True),('true','false','failure',False),
                          ('false','true','skipped',True),('false','false','skipped',True),('false','true','failure',False)]:
   with self.subTest(full=full,kvm=kvm,e2e=e2e):
    self.assertEqual(gate(full,kvm,e2e)==0,ok)
  # Only the KVM job may be missing.
  self.assertNotEqual(gate('true','false','skipped',other='skipped'),0)
  self.assertNotEqual(gate('false','false','skipped',other='skipped'),0)
 def test_release_candidates_run_full_validation(self):
  # A release candidate runs the same validation in full before anything
  # is built for it. (The upgrade-from-stable test is gone with the reset to
  # 0.1.0: nothing installed before it is upgraded in place.)
  text=(ROOT/'.github/workflows/validate.yml').read_text()
  release=(ROOT/'.github/workflows/release.yml').read_text()
  self.assertIn('uses: ./.github/workflows/validate.yml\n    with:\n      full: true',release)
  for name in ['build-release','build-macos']:
   needs=release.split('  '+name+':\n',1)[1].split('    steps:',1)[0]
   self.assertIn('validate',needs)
  # The state-compatibility tests run with the unit tests.
  self.assertIn('go test ./cmd/... ./internal/...',text)
 def test_package_matrix_builds_each_arch(self):
  with tempfile.TemporaryDirectory() as d:
   out=Path(d)/'out'
   subprocess.run([sys.executable,'scripts/release/select-packages.py'],cwd=ROOT,check=True,env={**os.environ,'PACKAGE':'node','GITHUB_OUTPUT':str(out)})
   matrix=json.loads(out.read_text().splitlines()[0].split('=',1)[1])['include']
  by_arch={(m['version'],m['arch']):m for m in matrix}
  self.assertEqual(by_arch[('22.24.0','arm64')]['runner'],'ubuntu-24.04-arm')
  self.assertIn('linux-arm64',by_arch[('22.24.0','arm64')]['source_url'])
  self.assertIn('linux-x64',by_arch[('22.24.0','amd64')]['source_url'])
  self.assertTrue(all('arm64' not in m for m in matrix))
  text=(ROOT/'.github/workflows/packages.yml').read_text()
  self.assertIn('image: ubuntu@sha256:',text)
  self.assertIn('runs-on: ${{ matrix.runner }}',text)
  self.assertNotIn("-name '*.tar.gz' -exec gh release upload",text)
  publish=text[text.index('  publish-index:'):text.index('  select:')]
  self.assertIn('environment: release',publish)
  self.assertIn('bin/jerboa-sign -in dist/publish/packages.json',publish)
  self.assertIn('packages.json.minisig',publish)
  # The existing index is verified before it is extended and signed again.
  # Only a signature made for the package index counts, and the base
  # index may not be older than the last publication.
  verify=publish.index('bin/jerboa-verify -purpose packages dist/publish/packages.json')
  # An unset variable is a record of 0, not "no check".
  self.assertIn("PKG_INDEX_MIN_SERIAL: ${{ vars.PKG_INDEX_MIN_SERIAL || '0' }}",publish)
  self.assertNotIn('PKG_INDEX_MIN_SERIAL: ${{ vars.PKG_INDEX_MIN_SERIAL }}',publish)
  # The published serial is recorded by the job when it holds a token that
  # may, and otherwise the summary carries the command.
  record=publish[publish.index('    - name: Record the published serial'):]
  self.assertLess(publish.index('cmp dist/publish/packages.json dist/public/packages.json'),publish.index('    - name: Record the published serial'))
  self.assertIn('SERIAL: ${{ steps.publish.outputs.serial }}',record)
  self.assertIn('VARIABLES_TOKEN: ${{ secrets.PKG_INDEX_VARIABLES_TOKEN }}',record)
  self.assertIn('GH_TOKEN="$VARIABLES_TOKEN" gh variable set PKG_INDEX_MIN_SERIAL --body "$SERIAL"',record)
  self.assertIn('::warning::',record)
  self.assertIn('GITHUB_STEP_SUMMARY',record)
  self.assertLess(publish.index('--pattern packages.json.minisig'),verify)
  self.assertLess(verify,publish.index('scripts/package-index.py'))
 def _select(self,recipes,package='all'):
  with tempfile.TemporaryDirectory() as d:
   (Path(d)/'scripts/release').mkdir(parents=True)
   (Path(d)/'scripts/release/packages.json').write_text(json.dumps(recipes))
   out=Path(d)/'out'
   subprocess.run([sys.executable,str(ROOT/'scripts/release/select-packages.py')],cwd=d,check=True,env={**os.environ,'PACKAGE':package,'GITHUB_OUTPUT':str(out)})
   return dict(l.split('=',1) for l in out.read_text().splitlines())
 def test_e2e_recipes_are_tested_before_they_are_published(self):
  db={'package':'db','version':'1.0','build_script':'scripts/build-db.sh','e2e':True}
  plain={'package':'plain','version':'2.0','build_script':'scripts/build-plain.sh'}
  arm={'package':'armdb','version':'3.0','build_script':'scripts/build-armdb.sh','arches':['arm64'],'e2e':True}
  out=self._select([db,plain,arm])
  # An e2e recipe gets one test, of its amd64 build; a recipe without e2e
  # and one with no amd64 build get none.
  self.assertEqual(json.loads(out['tests']),{'include':[{'package':'db','version':'1.0'}]})
  self.assertEqual(out['any_tests'],'true')
  matrix=json.loads(out['matrix'])['include']
  self.assertEqual(sorted((m['package'],m['arch']) for m in matrix),[('armdb','arm64'),('db','amd64'),('db','arm64'),('plain','amd64'),('plain','arm64')])
  self.assertTrue(all('e2e' not in m for m in matrix))
  out=self._select([db,plain],'plain')
  self.assertEqual(json.loads(out['tests']),{'include':[]})
  self.assertEqual(out['any_tests'],'false')
  # The index is published only when the tests ran and passed, or when
  # the selection had none to run.
  text=(ROOT/'.github/workflows/packages.yml').read_text()
  publish=text[text.index('  publish-index:'):text.index('  select:')]
  self.assertIn('- test-package',publish[:publish.index('runs-on:')])
  self.assertIn("needs.build-package.result == 'success'",publish)
  self.assertIn("(needs.test-package.result == 'success' || needs.test-package.result == 'skipped')",publish)
  test=text[text.index('  test-package:'):]
  self.assertIn("needs.select.outputs.any_tests == 'true'",test)
  self.assertIn('scripts/package-e2e.sh',test)
 def test_archive_package_keeps_empty_directories(self):
  import tarfile
  with tempfile.TemporaryDirectory() as d:
   root=Path(d)/'dist/pkg/postgresql/18.7'
   (root/'rootfs/var/lib/postgresql/data/pgdata/pg_notify').mkdir(parents=True)
   (root/'rootfs/var/lib/postgresql/data/pgdata/PG_VERSION').write_text('18\n')
   (root/'rootfs/var/lib/postgresql/data/pgdata/global').mkdir()
   (root/'rootfs/var/lib/postgresql/data/pgdata/global/pg_control').write_text('x')
   (root/'postgres').write_text('ELF')
   (root/'postgres').chmod(0o755)
   home=Path(d)/'home'
   subprocess.run([sys.executable,str(ROOT/'scripts/release/archive-package.py')],cwd=d,check=True,env={**os.environ,'HOME':str(home),'PACKAGE_NAME':'postgresql','PACKAGE_VERSION':'18.7'})
   metas=list((home/'.jerboa/packages/postgresql/18.7').rglob('meta.json'))
   self.assertEqual(len(metas),1)
   meta=json.loads(metas[0].read_text())
   self.assertEqual(meta['program_path'],'/usr/local/bin/postgres')
   archive=metas[0].parent/'files.tar.gz'
   self.assertEqual(meta['sha256'],hashlib.sha256(archive.read_bytes()).hexdigest())
   # Pin content_digest against internal/package/content.go digestEntries format:
   # "<644|755> <sha256> <path>\n" over regular files only, sorted by path.
   elf_sha=hashlib.sha256(b'ELF').hexdigest()
   ver_sha=hashlib.sha256(b'18\n').hexdigest()
   ctl_sha=hashlib.sha256(b'x').hexdigest()
   want_lines=''.join([
    f'755 {elf_sha} usr/local/bin/postgres\n',
    f'644 {ver_sha} var/lib/postgresql/data/pgdata/PG_VERSION\n',
    f'644 {ctl_sha} var/lib/postgresql/data/pgdata/global/pg_control\n',
   ])
   self.assertEqual(meta['content_digest'],'sha256:'+hashlib.sha256(want_lines.encode()).hexdigest())
   with tarfile.open(archive,'r:gz') as tf:
    names={m.name.rstrip('/'):m for m in tf.getmembers()}
   # The empty directory is archived; a directory with entries comes with them.
   self.assertIn('var/lib/postgresql/data/pgdata/pg_notify',names)
   self.assertTrue(names['var/lib/postgresql/data/pgdata/pg_notify'].isdir())
   self.assertIn('var/lib/postgresql/data/pgdata/PG_VERSION',names)
   self.assertIn('var/lib/postgresql/data/pgdata/global/pg_control',names)
   self.assertNotIn('var/lib/postgresql/data/pgdata/global',names)
   self.assertIn('usr/local/bin/postgres',names)
 def test_archive_package_symlinks_and_ldd_closure(self):
  import tarfile
  with tempfile.TemporaryDirectory() as d:
   dp=Path(d)
   root=dp/'dist/pkg/ruby/3.4.13'
   (root/'rootfs/usr/local/lib').mkdir(parents=True)
   (root/'rootfs/usr/local/lib/libruby.so.3.4').write_bytes(b'LIBDATA')
   os.symlink('libruby.so.3.4',root/'rootfs/usr/local/lib/libruby.so')
   # Fake ELF binary (starts with \x7fELF, little-endian x86_64 machine=62).
   elf_hdr=b'\x7fELF\x02\x01\x01' + b'\x00'*11 + b'\x3e\x00' + b'\x00'*44
   (root/'ruby').write_bytes(elf_hdr)
   (root/'ruby').chmod(0o755)
   # Fake shared library + fake ldd on PATH to exercise ldd_deps closure.
   fake_lib=dp/'libfake.so.1'
   fake_lib.write_bytes(b'SHAREDLIB')
   fake_bin=dp/'bin';fake_bin.mkdir()
   fake_ldd=fake_bin/'ldd'
   fake_ldd.write_text(f'#!/bin/sh\necho "libfake.so.1 => {fake_lib} (0x00007f000000)"\n')
   fake_ldd.chmod(0o755)
   home=dp/'home'
   env={**os.environ,'HOME':str(home),'PATH':str(fake_bin)+os.pathsep+os.environ.get('PATH',''),'PACKAGE_NAME':'ruby','PACKAGE_VERSION':'3.4.13'}
   subprocess.run([sys.executable,str(ROOT/'scripts/release/archive-package.py')],cwd=d,check=True,env=env)
   archive=next((home/'.jerboa/packages/ruby/3.4.13').rglob('files.tar.gz'))
   with tarfile.open(archive,'r:gz') as tf:
    members={m.name:m for m in tf.getmembers()}
   self.assertIn('usr/local/lib/libruby.so',members)
   self.assertTrue(members['usr/local/lib/libruby.so'].issym())
   self.assertEqual(members['usr/local/lib/libruby.so'].linkname,'libruby.so.3.4')
   lib_guest=str(fake_lib).lstrip('/')
   self.assertIn(lib_guest,members)
   self.assertTrue(members[lib_guest].isfile())
   # A relative symlink escaping rootfs/ must be rejected rather than dereferenced.
   (dp/'host-secret.txt').write_text('secret')
   os.symlink('../../../../../../host-secret.txt',root/'rootfs/usr/local/lib/escape')
   res=subprocess.run([sys.executable,str(ROOT/'scripts/release/archive-package.py')],cwd=d,env=env,capture_output=True,text=True)
   self.assertNotEqual(res.returncode,0)
   self.assertIn('escapes rootfs',res.stderr)
 def test_package_index_is_immutable(self):
  script=ROOT/'scripts/package-index.py'
  def stage(root,data,content):
   d=Path(root)/'pkg'/'linux-amd64';d.mkdir(parents=True)
   (d/'files.tar.gz').write_bytes(data)
   (d/'meta.json').write_text(json.dumps({'name':'pkg','version':'1.0.0','platform':'linux/amd64','sha256':hashlib.sha256(data).hexdigest(),'size':len(data),'content_digest':content}))
  def publish(src,dst):
   return subprocess.run([sys.executable,str(script),src,dst,'o/r'],capture_output=True,text=True)
  with tempfile.TemporaryDirectory() as a,tempfile.TemporaryDirectory() as b,tempfile.TemporaryDirectory() as c,tempfile.TemporaryDirectory() as dst:
   stage(a,b'first','sha256:'+'1'*64)
   r=publish(a,dst);self.assertEqual(r.returncode,0,r.stderr)
   self.assertEqual(r.stdout.split(),['pkg-1.0.0-linux-amd64.tar.gz'])
   before=(Path(dst)/'packages.json').read_text()
   # Same content in a different archive: kept, nothing new to upload.
   stage(b,b'repacked','sha256:'+'1'*64)
   r=publish(b,dst);self.assertEqual(r.returncode,0,r.stderr);self.assertEqual(r.stdout,'')
   self.assertEqual((Path(dst)/'packages.json').read_text(),before)
   # Different content under the same version: refused, index untouched.
   stage(c,b'changed','sha256:'+'2'*64)
   r=publish(c,dst);self.assertNotEqual(r.returncode,0);self.assertIn('Refusing to republish',r.stderr)
   self.assertEqual((Path(dst)/'packages.json').read_text(),before)
 def test_package_index_keeps_published_unreproducible_builds(self):
  # A database recipe initializes its data directory at build time (initdb,
  # mysqld --initialize): every build has other content. A rebuild of a
  # published version is dropped, not a conflict that stops the whole
  # publication; a reproducible recipe still conflicts, and a new version
  # of either is published.
  script=ROOT/'scripts/package-index.py'
  def stage(root,name,version,data,content):
   d=Path(root)/name/version/'linux-amd64';d.mkdir(parents=True)
   (d/'files.tar.gz').write_bytes(data)
   (d/'meta.json').write_text(json.dumps({'name':name,'version':version,'platform':'linux/amd64','sha256':hashlib.sha256(data).hexdigest(),'size':len(data),'content_digest':content}))
  with tempfile.TemporaryDirectory() as t:
   t=Path(t);recipes=t/'recipes.json';dst=t/'dst';dst.mkdir()
   recipes.write_text(json.dumps([{'package':'db','version':'1.0','reproducible':False},{'package':'app','version':'1.0'}]))
   def publish(src):
    return subprocess.run([sys.executable,str(script),str(src),str(dst),'o/r',str(recipes)],capture_output=True,text=True)
   stage(t/'a','db','1.0',b'db-first','sha256:'+'1'*64)
   stage(t/'a','app','1.0',b'app-first','sha256:'+'3'*64)
   r=publish(t/'a');self.assertEqual(r.returncode,0,r.stderr)
   before=(dst/'packages.json').read_text()
   # The database rebuilt with other content, the app unchanged: nothing
   # to upload, the published entry stays.
   stage(t/'b','db','1.0',b'db-second','sha256:'+'2'*64)
   stage(t/'b','app','1.0',b'app-first','sha256:'+'3'*64)
   r=publish(t/'b');self.assertEqual(r.returncode,0,r.stderr);self.assertEqual(r.stdout,'')
   self.assertIn('db:1.0 (linux/amd64) is already published; its build is not reproducible',r.stderr)
   self.assertEqual((dst/'packages.json').read_text(),before)
   self.assertEqual((dst/'db-1.0-linux-amd64.tar.gz').read_bytes(),b'db-first')
   # The reproducible app with other content is still refused.
   stage(t/'c','db','1.0',b'db-third','sha256:'+'4'*64)
   stage(t/'c','app','1.0',b'app-changed','sha256:'+'5'*64)
   r=publish(t/'c');self.assertNotEqual(r.returncode,0)
   self.assertIn('Refusing to republish with different content (bump the version instead): app:1.0',r.stderr)
   self.assertNotIn('db:1.0 (',r.stderr.split('Refusing',1)[1])
   self.assertEqual((dst/'packages.json').read_text(),before)
   # A new version of the database is published as any other.
   stage(t/'d','db','1.1',b'db-new','sha256:'+'6'*64)
   r=publish(t/'d');self.assertEqual(r.returncode,0,r.stderr)
   self.assertEqual(r.stdout.split(),['db-1.1-linux-amd64.tar.gz'])
   # Only a boolean marks a recipe.
   recipes.write_text(json.dumps([{'package':'db','version':'1.0','reproducible':'no'}]))
   r=publish(t/'b');self.assertNotEqual(r.returncode,0);self.assertIn('reproducible must be true or false',r.stderr)
 def test_database_recipes_are_marked_unreproducible(self):
  # The recipes that initialize a data directory at build time, and only
  # those, are marked; the mark stays out of the build matrix.
  recipes=json.loads((ROOT/'scripts/release/packages.json').read_text())
  initializing={'scripts/build-postgresql.sh','scripts/build-mysql.sh'}
  for r in recipes:
   with self.subTest(recipe=r['package']+':'+r['version']):
    self.assertEqual(r.get('reproducible',True),r['build_script'] not in initializing)
  self.assertTrue(any(r['build_script'] in initializing for r in recipes))
  db={'package':'db','version':'1.0','build_script':'scripts/build-db.sh','reproducible':False}
  matrix=json.loads(self._select([db])['matrix'])['include']
  self.assertTrue(matrix and all('reproducible' not in m for m in matrix))
  # The publish job reads the recipes of the commit it runs on.
  text=(ROOT/'.github/workflows/packages.yml').read_text()
  self.assertIn('python3 scripts/package-index.py "$RUNNER_TEMP/artifacts/packages" dist/publish "$GH_REPO" >',text)
 def test_package_index_refuses_foreign_urls(self):
  script=ROOT/'scripts/package-index.py'
  with tempfile.TemporaryDirectory() as src,tempfile.TemporaryDirectory() as dst:
   d=Path(src)/'pkg'/'linux-amd64';d.mkdir(parents=True)
   (d/'files.tar.gz').write_bytes(b'new')
   (d/'meta.json').write_text(json.dumps({'name':'pkg','version':'2.0.0','platform':'linux/amd64','sha256':hashlib.sha256(b'new').hexdigest(),'size':3}))
   good='https://github.com/o/r/releases/download/pkg-index/old-1.0.0-linux-amd64.tar.gz'
   for url,ok in [(good,True),('https://example.com/old.tar.gz',False),(good.replace('o/r','x/r'),False),(good.replace('old-1.0.0','other'),False)]:
    with self.subTest(url=url):
     (Path(dst)/'packages.json').write_text(json.dumps({'packages':{'old':[{'version':'1.0.0','platform':'linux/amd64','sha256':'0'*64,'size':1,'url':url}]}}))
     r=subprocess.run([sys.executable,str(script),src,dst,'o/r'],capture_output=True,text=True)
     self.assertEqual(r.returncode==0,ok,r.stderr)
     if not ok:self.assertIn('points outside the package index',r.stderr)
 def test_package_index_moves_entries_of_a_transferred_repository(self):
  script=ROOT/'scripts/package-index.py'
  with tempfile.TemporaryDirectory() as src,tempfile.TemporaryDirectory() as dst:
   d=Path(src)/'pkg'/'linux-amd64';d.mkdir(parents=True)
   (d/'files.tar.gz').write_bytes(b'new')
   (d/'meta.json').write_text(json.dumps({'name':'pkg','version':'2.0.0','platform':'linux/amd64','sha256':hashlib.sha256(b'new').hexdigest(),'size':3}))
   old='https://github.com/AitorConS/jerboa/releases/download/pkg-index/old-1.0.0-linux-amd64.tar.gz'
   for url,ok in [(old,True),(old.replace('old-1.0.0','other'),False),(old.replace('AitorConS','x'),False)]:
    with self.subTest(url=url):
     (Path(dst)/'packages.json').write_text(json.dumps({'packages':{'old':[{'version':'1.0.0','platform':'linux/amd64','sha256':'0'*64,'size':1,'url':url}]}}))
     r=subprocess.run([sys.executable,str(script),src,dst,'JerboaVM/jerboa'],capture_output=True,text=True)
     self.assertEqual(r.returncode==0,ok,r.stderr)
     if ok:
      entry=json.loads((Path(dst)/'packages.json').read_text())['packages']['old'][0]
      self.assertEqual(entry['url'],old.replace('AitorConS','JerboaVM'))
     else:self.assertIn('points outside the package index',r.stderr)
   # Another repository never accepts the old owner's URLs.
   (Path(dst)/'packages.json').write_text(json.dumps({'packages':{'old':[{'version':'1.0.0','platform':'linux/amd64','sha256':'0'*64,'size':1,'url':old}]}}))
   r=subprocess.run([sys.executable,str(script),src,dst,'o/r'],capture_output=True,text=True)
   self.assertNotEqual(r.returncode,0)
 def test_package_index_serial_and_floor(self):
  script=ROOT/'scripts/package-index.py'
  def stage(root,version):
   d=Path(root)/version;d.mkdir(parents=True)
   data=version.encode()
   (d/'files.tar.gz').write_bytes(data)
   (d/'meta.json').write_text(json.dumps({'name':'pkg','version':version,'platform':'linux/amd64','sha256':hashlib.sha256(data).hexdigest(),'size':len(data)}))
  def publish(src,dst,floor=''):
   env=dict(os.environ,PKG_INDEX_MIN_SERIAL=floor)
   return subprocess.run([sys.executable,str(script),src,dst,'o/r'],capture_output=True,text=True,env=env)
  def index(dst):return json.loads((Path(dst)/'packages.json').read_text())
  with tempfile.TemporaryDirectory() as src,tempfile.TemporaryDirectory() as dst:
   stage(src,'1.0.0')
   r=publish(src,dst);self.assertEqual(r.returncode,0,r.stderr)
   first=index(dst)
   self.assertEqual((first['purpose'],first['serial']),('jerboa-package-index',1))
   self.assertRegex(first['generated'],r'^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ$')
   # Nothing new: the index, serial included, is unchanged.
   r=publish(src,dst,'1');self.assertEqual(r.returncode,0,r.stderr);self.assertEqual(index(dst),first)
   stage(src,'2.0.0')
   r=publish(src,dst,'1');self.assertEqual(r.returncode,0,r.stderr);self.assertEqual(index(dst)['serial'],2)
   # A base older than the last publication is refused, as is a legacy one
   # once a floor is set, and a document that is not a package index.
   (Path(dst)/'packages.json').write_text(json.dumps(first))
   r=publish(src,dst,'2');self.assertNotEqual(r.returncode,0);self.assertIn('older than the last publication',r.stderr)
   (Path(dst)/'packages.json').write_text(json.dumps({'packages':{}}))
   r=publish(src,dst,'2');self.assertNotEqual(r.returncode,0);self.assertIn('older than the last publication',r.stderr)
   for bad in [{'purpose':'stable','serial':3,'packages':{}},{'serial':3,'packages':{}},{'purpose':'jerboa-package-index','serial':'3','packages':{}}]:
    (Path(dst)/'packages.json').write_text(json.dumps(bad))
    r=publish(src,dst);self.assertNotEqual(r.returncode,0,bad)
 def test_package_index_floor_cannot_fall_behind(self):
  script=ROOT/'scripts/package-index.py'
  def stage(root,version):
   d=Path(root)/version;d.mkdir(parents=True)
   data=version.encode()
   (d/'files.tar.gz').write_bytes(data)
   (d/'meta.json').write_text(json.dumps({'name':'pkg','version':version,'platform':'linux/amd64','sha256':hashlib.sha256(data).hexdigest(),'size':len(data)}))
  def publish(src,dst,floor):
   env={k:v for k,v in os.environ.items() if k!='PKG_INDEX_MIN_SERIAL'}
   if floor is not None:env['PKG_INDEX_MIN_SERIAL']=floor
   return subprocess.run([sys.executable,str(script),src,dst,'o/r'],capture_output=True,text=True,env=env)
  def serial(dst):return json.loads((Path(dst)/'packages.json').read_text())['serial']
  with tempfile.TemporaryDirectory() as src,tempfile.TemporaryDirectory() as dst:
   # The workflow passes 0 while the variable does not exist: the first
   # serial is published against it.
   stage(src,'1.0.0')
   r=publish(src,dst,'0');self.assertEqual(r.returncode,0,r.stderr);self.assertEqual(serial(dst),1)
   # The variable was not raised: the next publication stops, changes
   # nothing and says exactly what to run.
   stage(src,'2.0.0');before=(Path(dst)/'packages.json').read_text()
   for floor in ['0',' 0 ']:
    r=publish(src,dst,floor);self.assertNotEqual(r.returncode,0)
    self.assertIn('was not raised after the last publication',r.stderr)
    self.assertIn('gh variable set PKG_INDEX_MIN_SERIAL --body 1\n',r.stderr)
    self.assertIn('Never lower the variable',r.stderr)
    self.assertEqual(r.stdout,'')
    self.assertEqual((Path(dst)/'packages.json').read_text(),before)
    self.assertFalse((Path(dst)/'pkg-2.0.0-linux-amd64.tar.gz').exists())
   # Raised: the publication goes through. Without the variable in the
   # environment (local use) nothing is compared.
   r=publish(src,dst,'1');self.assertEqual(r.returncode,0,r.stderr);self.assertEqual(serial(dst),2)
   stage(src,'3.0.0')
   r=publish(src,dst,None);self.assertEqual(r.returncode,0,r.stderr);self.assertEqual(serial(dst),3)
 def test_release_binaries_are_built_with_the_stable_floor(self):
  # Clients refuse stable manifests older than the floor compiled into
  # them. The candidate takes it from the live manifest (lock) and every
  # jerboa and jerboad it builds must be linked with it; assembly then
  # looks for it in each binary.
  flag='-X github.com/AitorConS/jerboa/internal/release.MinStableGenerated='
  spec=importlib.util.spec_from_file_location('candidate',Path(__file__).with_name('candidate.py'))
  candidate=importlib.util.module_from_spec(spec);spec.loader.exec_module(candidate)
  self.assertEqual(candidate.FLOOR_FLAG,flag)
  text=(ROOT/'.github/workflows/release.yml').read_text()
  self.assertIn('min_stable_generated: ${{ steps.lock.outputs.min_stable_generated }}',text.split('  validate:\n',1)[0])
  builds=0
  for path in [ROOT/'.github/workflows/release.yml',ROOT/'scripts/build-macos.sh']:
   source=path.read_text()
   # A build command, with its continuation lines.
   for command in re.findall(r'(?m)^.*\bgo[", ]+build\b(?:.*\\\n)*.*$',source):
    if not re.search(r'\./cmd/(jerboa|jerboad|\{name\})(\s|"|\]|$)',command):continue
    builds+=1
    with self.subTest(file=path.name,command=command.strip()[:60]):
     self.assertTrue(flag in command or '$floor' in command or '${floor}' in command or ' flags,' in command,command)
   if path.suffix!='.yml':
    self.assertIn(flag.split('=')[0]+'=',source)
    self.assertIn('JERBOA_MIN_STABLE_GENERATED',source)
  self.assertEqual(builds,4)
  # The reproducible macOS build compiles nothing itself: it runs
  # build-macos.sh, so the floor must reach that script.
  repro=(ROOT/'scripts/build-macos-reproducible.py').read_text()
  self.assertNotRegex(repro,r'\bgo[", ]+build\b')
  self.assertIn('"scripts/build-macos.sh"',repro)
  self.assertIn('env["JERBOA_MIN_STABLE_GENERATED"] = args.min_stable_generated',repro)
  def job(name,next_job):return text.split('  '+name+':\n',1)[1].split('  '+next_job+':\n',1)[0]
  self.assertIn('MIN_STABLE_GENERATED: ${{ needs.inputs.outputs.min_stable_generated }}',job('build-release','build-macos'))
  self.assertEqual(job('build-release','build-macos').count(flag+'${MIN_STABLE_GENERATED}'),2)
  self.assertIn('JERBOA_MIN_STABLE_GENERATED: ${{ needs.inputs.outputs.min_stable_generated }}',job('build-macos','windows'))
 def test_security_policy_names_the_embedded_release_key(self):
  # SECURITY.md tells people how to check a download: the key it gives must
  # be the one the installer and the CLI trust.
  policy=(ROOT/'SECURITY.md').read_text()
  installer=re.search(r'(?m)^PUBLIC_KEY="(RW[A-Za-z0-9+/=]+)"$',(ROOT/'scripts/install.sh').read_text()).group(1)
  cli=re.search(r'const PublicKeyB64 = "(RW[A-Za-z0-9+/=]+)"',(ROOT/'internal/release/config.go').read_text()).group(1)
  self.assertEqual(installer,cli)
  self.assertEqual(set(re.findall(r'RW[A-Za-z0-9+/=]{50,}',policy)),{cli})
  self.assertIn('https://github.com/JerboaVM/jerboa/security/advisories/new',policy)
 def test_release_binaries_carry_no_build_paths(self):
  # Released jerboa and jerboad are built like `make build`: without the
  # runner's checkout and module cache paths.
  text=(ROOT/'.github/workflows/release.yml').read_text()
  builds=re.findall(r'(?m)^.*\bgo build\b(?:.*\\\n)*.*\./cmd/jerboad?$',text)
  self.assertEqual(len(builds),2)
  for command in builds:
   with self.subTest(command=command.strip()[:60]):
    self.assertIn('go build -trimpath ',command)
    self.assertIn('-X main.version=${CLI_VERSION}',command)
  self.assertIn('BUILDFLAGS       := -trimpath',(ROOT/'Makefile').read_text())
 def test_candidate_checks_the_installed_runner_guard(self):
  text=(ROOT/'.github/workflows/validate.yml').read_text()
  e2e=text.split('  e2e-tests:',1)[1].split('  release-tests:',1)[0]
  check=e2e.index('kvm-runner-guard.py check-installed')
  self.assertIn("if: github.workflow == 'Build release candidate'\n      run: python3 scripts/release/kvm-runner-guard.py check-installed",e2e)
  self.assertLess(check,e2e.index('scripts/run-e2e.sh'))
  release=(ROOT/'.github/workflows/release.yml').read_text()
  self.assertIn('name: Build release candidate\n',release)
  self.assertIn('uses: ./.github/workflows/validate.yml\n    with:\n      full: true',release)
 def test_kvm_jobs_that_run_as_root_clean_the_runner(self):
  # Processes started under sudo outlive a cancelled job: the runner kills
  # only its own user's. Each KVM job that starts some removes what an
  # earlier run left before it does, and what its own left afterwards,
  # whatever its other steps did.
  cleanup='python3 scripts/release/kvm-runner-cleanup.py'
  starters=('scripts/run-e2e.sh','scripts/nightly-image-bench.sh start')
  # sudo other than the hint to join the kvm group and the probe that
  # reports whether passwordless sudo works.
  as_root=re.compile(r'\bsudo\b(?! usermod)(?! -n true 2>/dev/null &&)')
  rooted,unrooted=set(),set()
  for path in sorted((ROOT/'.github/workflows').glob('*.yml')):
   text=path.read_text()
   for job in re.split(r'\n  (?=[\w-]+:\n)',text.split('\njobs:\n',1)[1]):
    if 'self-hosted' not in job or not re.search(r'(- kvm\n|, kvm\])',job):continue
    name=f'{path.name}:{job.split(":",1)[0]}'
    # Comments say "sudo" too; only what runs counts. The split takes the
    # newline that ends a job's last line.
    job='\n'.join(l for l in job.split('\n') if not l.lstrip().startswith('#'))+'\n'
    if not any(s in job for s in starters) and not as_root.search(job):
     unrooted.add(name);continue
    rooted.add(name)
    with self.subTest(job=name):
     first=min([job.index(s) for s in starters if s in job]+[m.start() for m in as_root.finditer(job)])
     last=max([job.rindex(s) for s in starters if s in job]+[m.start() for m in as_root.finditer(job)])
     self.assertLess(job.index(cleanup+'\n'),first)
     after=job.index(cleanup+' --after\n')
     self.assertLess(last,after)
     # Also when the job failed or was cancelled.
     self.assertIn('if: always()\n      run: '+cleanup+' --after\n',job)
  self.assertEqual(rooted,{'validate.yml:e2e-tests','nightly.yml:e2e-tests','nightly.yml:image-benchmarks'})
  # These run everything as the runner user, which the runner kills when a
  # job ends or is cancelled: the benchmarks are go test. A new KVM job
  # lands in one list or the other on purpose.
  self.assertEqual(unrooted,{'nightly.yml:benchmarks'})
 def test_promotion_runs_from_a_checkout_that_holds_the_evidence(self):
  # promote reads docs/releases/<version>/native-macos.json from its own
  # checkout of main, never from the candidate.
  text=(ROOT/'.github/workflows/promote.yml').read_text()
  self.assertLess(text.index('actions/checkout@'),text.index('candidate.py promote'))
  self.assertNotIn('ref:',text)
 def test_release_jobs_restore_no_build_cache(self):
  # A cache entry can be written by any earlier job on main. The jobs that
  # build what ships, and the ones that build and run the signer, compile
  # from source only.
  for name in ('release.yml','promote.yml'):
   text=(ROOT/'.github/workflows'/name).read_text()
   self.assertNotIn('cache: true',text,name)
   self.assertNotIn('actions/cache@',text,name)
   self.assertEqual(text.count('actions/setup-go@'),text.count('cache: false'),name)
 def test_windows_installer_is_named_after_the_release(self):
  # windows-sign packages a fresh checkout of the Desktop repository, whose
  # package.json has the Desktop's own version (0.51.2 when v0.1.2 was
  # built): without the release's, the installer and latest.yml are named
  # after it and assembly cannot find jerboa-desktop-setup-<version>.exe.
  text=(ROOT/'.github/workflows/release.yml').read_text()
  sign=text.split('  windows-sign:\n',1)[1].split('\n  assemble:\n',1)[0]
  step=sign.split('- name: Package and sign the Windows installer',1)[1].split('- name:',1)[0]
  self.assertIn('-c.extraMetadata.version="${VERSION#v}"',step)
  self.assertIn('VERSION: ${{ needs.inputs.outputs.version }}',step)
 def test_promotion_gives_the_bucket_keys_to_one_step(self):
  text=(ROOT/'.github/workflows/promote.yml').read_text()
  self.assertEqual(text.count('secrets.AWS_SECRET_ACCESS_KEY'),1)
  self.assertEqual(text.count('secrets.AWS_ACCESS_KEY_ID'),1)
  step=text.split('- name: Verify and promote existing bytes',1)[1].split('- name:',1)[0]
  self.assertIn('secrets.AWS_SECRET_ACCESS_KEY',step)
  self.assertIn('secrets.JERBOA_MINISIGN_SEED',step)
 def test_website_dispatch_uses_its_own_token(self):
  # The website repo is owned by a different account than the Desktop repo,
  # so the dispatch needs a token scoped to that repo alone.
  text=(ROOT/'.github/workflows/promote.yml').read_text()
  step=text.split('- name: Trigger website synchronization',1)[1].split('- name:',1)[0]
  self.assertIn('GH_TOKEN: ${{ secrets.WEBSITE_DISPATCH_TOKEN }}',step)
  self.assertNotIn('DESKTOP_REPO_TOKEN',text)
 def test_release_runtime_is_pinned_and_attested(self):
  # A release signs Spark, the Rust kernel and burrow into its manifest.
  # Each is fetched from the lock files of the release's commit, by digest,
  # and its build provenance is required, not best effort.
  text=(ROOT/'.github/workflows/release.yml').read_text()
  def job(name,next_job):return text.split('  '+name+':\n',1)[1].split('  '+next_job+':\n',1)[0]
  macos=job('build-macos','windows')
  fetch=macos.split('scripts/rust-kernel.sh',1)[0].rsplit('    - name:',1)[1]
  self.assertIn("REQUIRE_PROVENANCE: '1'",fetch)
  self.assertIn('--runtime-dir "$RUNNER_TEMP/rust-kernel"',macos)
  assemble=text.split('  assemble:\n',1)[1]
  self.assertIn('python3 scripts/release/candidate.py runtime',assemble)
  self.assertLess(assemble.index('candidate.py runtime'),assemble.index('candidate.py assemble'))
  for path in ['spark.lock','rust-kernel.lock']:
   lock=(ROOT/path).read_text()
   self.assertRegex(lock,r'(?m)^commit=[0-9a-f]{40}$',path)
   self.assertRegex(lock,r'(?m)^asset \S+ [0-9a-f]{64}$',path)
  for script in ['scripts/spark.sh','scripts/rust-kernel.sh']:
   self.assertIn('REQUIRE_PROVENANCE',(ROOT/script).read_text(),script)
   # The same rule as assembly: built by the release workflow at the pinned tag.
   self.assertIn('--source-ref "refs/tags/v$version"',(ROOT/script).read_text(),script)
  source=(ROOT/'scripts/release/candidate.py').read_text()
  self.assertIn("'--signer-workflow'",source)
  self.assertIn("'--source-ref'",source)
 def test_every_copy_of_the_windows_binaries_takes_the_whole_artifact(self):
  # artifact-digest.py copy refuses an artifact holding other files than the
  # ones named: the Windows job and assembly read the same artifact, so both
  # must name every file build-release uploads into it.
  text=(ROOT/'.github/workflows/release.yml').read_text()
  win=text.split('  windows:\n',1)[1].split('  assemble:\n',1)[0]
  assemble=text.split('  assemble:\n',1)[1]
  build=text.split('  build-release:\n',1)[1].split('  build-macos:\n',1)[0]
  uploaded={'jerboa-windows-amd64.exe','jerboad-windows-amd64.exe'}|set(re.findall(r'--out dist/(\S+)',build))
  copied=win.split('artifact-digest.py copy "$A/binaries-windows-amd64" cli',1)[1].split('\n',2)[1].split()
  placed=assemble.split('place binaries-windows-amd64 dist',1)[1].split('\n',1)[0].split()
  self.assertEqual(set(copied),uploaded)
  self.assertEqual(set(placed),uploaded)
 def test_desktop_windows_ships_the_locked_engine(self):
  # The Windows installer runs the engine natively. jerboad.exe comes from
  # the digest-checked build artifact with its own candidate manifest; Spark,
  # the kernel and burrow come from the locks with provenance required; and
  # the packaged installer is checked for every piece before it is recorded.
  text=(ROOT/'.github/workflows/release.yml').read_text()
  win=text.split('  windows:\n',1)[1].split('  assemble:\n',1)[0]
  build=text.split('  build-release:\n',1)[1].split('  build-macos:\n',1)[0]
  self.assertIn('candidate.py cli --file dist/jerboad-windows-amd64.exe --version "$CLI_VERSION" --out dist/daemon-manifest.json',build)
  verify=win.index('artifact-digest.py verify "$BINARIES" "$A/binaries-windows-amd64"')
  copy=win.index('jerboa-windows-amd64.exe manifest.json jerboad-windows-amd64.exe daemon-manifest.json')
  self.assertLess(verify,copy)
  fetch=win.split('scripts/rust-kernel.sh',1)[0].rsplit('    - name:',1)[1]
  self.assertIn("REQUIRE_PROVENANCE: '1'",fetch)
  self.assertIn('scripts/spark.sh "$RUNNER_TEMP/spark"',fetch)
  stage=win.index('node scripts/stage-candidate.mjs')
  self.assertLess(win.index('scripts/rust-kernel.sh "$RUNNER_TEMP/rust-kernel"'),stage)
  self.assertIn('../cli/daemon-manifest.json ../cli/jerboad-windows-amd64.exe "$RUNNER_TEMP/spark" "$RUNNER_TEMP/rust-kernel"',win)
  check=win.split('- name: Check the engine the installer carries',1)[1].split('    - name:',1)[0]
  for f in ['jerboa.exe','jerboad.exe','spark.exe','burrow.exe','jkernel','engine-version.txt','LICENSE-spark.txt']:
   self.assertIn(f,check,f)
  self.assertIn('test "$(cat engine-version.txt)" = "$VERSION"',check)
  self.assertLess(win.index('Check the engine the installer carries'),win.index('record desktop_windows_sha256'))
 def test_installer_pins_the_locked_spark_and_kernel(self):
  # The Linux installer downloads Spark, the Rust kernel and burrow by URL
  # and digest: they must be the Linux x86_64 and aarch64 assets of the lock
  # files the release was built and tested with.
  script=(ROOT/'scripts/install.sh').read_text()
  def pin(name):
   return re.search(rf'(?m)^{name}=(\S+)$',script).group(1)
  def lock(path):
   text=(ROOT/path).read_text()
   fields={k:re.search(rf'(?m)^{k}=(\S+)$',text).group(1) for k in ['repo','version']}
   assets=dict(re.findall(r'(?m)^asset (\S+) ([0-9a-f]{64})$',text))
   return fields,assets
  for suffix,arch in [('X86_64','x86_64'),('AARCH64','aarch64')]:
   for prefix,path,asset in [('SPARK','spark.lock',f'spark-{arch}-unknown-linux-musl.tar.gz'),
                             ('KERNEL','rust-kernel.lock',f'jerboa-kernel-{{version}}-{arch}.boot'),
                             ('BURROW','rust-kernel.lock',f'burrow-{{version}}-linux-{arch}')]:
    fields,assets=lock(path)
    name=asset.format(version=fields['version'])
    self.assertEqual(pin(f'{prefix}_URL_{suffix}'),f"https://github.com/{fields['repo']}/releases/download/v{fields['version']}/{name}",f'{prefix}_{suffix}')
    self.assertEqual(pin(f'{prefix}_SHA256_{suffix}'),assets[name],f'{prefix}_{suffix}')
 def test_signing_secrets_only_reach_packaging(self):
  text=(ROOT/'.github/workflows/release.yml').read_text()
  for secret in ['secrets.CSC_LINK','secrets.CSC_KEY_PASSWORD']:
   self.assertEqual(text.count(secret),1)
  step=text[text.rindex('    - name:',0,text.index('secrets.CSC_LINK')):text.index('secrets.CSC_LINK')]
  self.assertIn('electron-builder --win',step)
  for command in ['npm ci','npm install','npm run','node ']:
   self.assertNotIn(command,step)
 def test_signing_job_runs_no_dependency_code_before_packaging(self):
  # The job that holds the code-signing certificate installs the Desktop
  # dependencies without their install scripts and runs none of the build:
  # that happens in the job before it, which never sees the certificate.
  text=(ROOT/'.github/workflows/release.yml').read_text()
  build=text.split('  windows:\n',1)[1].split('  windows-sign:\n',1)[0]
  sign=text.split('  windows-sign:\n',1)[1].split('  assemble:\n',1)[0]
  self.assertNotIn('CSC_',build)
  self.assertIn('npm ci\n',build)
  self.assertIn('npm run build',build)
  for secret in ['secrets.CSC_LINK','secrets.CSC_KEY_PASSWORD']:
   self.assertIn(secret,sign)
  runs='\n'.join(l for l in sign.split('\n') if not l.lstrip().startswith('#'))
  self.assertEqual(re.findall(r'npm ci[^\n]*',runs),['npm ci --ignore-scripts'])
  for command in ['npm install','npm run','node ','npm exec','npm rebuild','yarn','pnpm']:
   self.assertNotIn(command,runs)
  self.assertEqual(re.findall(r'npx [^\n]*',runs),['npx --no-install electron-builder --win --publish never -c.extraMetadata.version="${VERSION#v}"'])
  # What the build job produced is checked against its recorded digest and
  # put only where the packager reads data, never code, after the install.
  self.assertIn('desktop_windows_app_sha256: ${{ steps.digest.outputs.desktop_windows_app_sha256 }}',build)
  self.assertIn('APP: ${{ needs.windows.outputs.desktop_windows_app_sha256 }}',sign)
  verify=sign.index('artifact-digest.py verify "$APP" "$A"')
  copies=re.findall(r'artifact-digest\.py copy (\S+) (\S+)',sign)
  self.assertEqual(copies,[('"$A/out"','desktop/out'),('"$A/vendor/cli"','desktop/vendor/cli'),('"$A/vendor/notices"','desktop/vendor/notices')])
  install=sign.index('npm ci --ignore-scripts')
  first_copy=sign.index('artifact-digest.py copy')
  self.assertLess(install,verify);self.assertLess(verify,first_copy)
  self.assertLess(first_copy,sign.index('electron-builder --win'))
  # The release records the installer the signing job made.
  self.assertIn('DESKTOP_WINDOWS: ${{ needs.windows-sign.outputs.desktop_windows_sha256 }}',text)
  self.assertIn('record desktop_windows_sha256',sign)
 def test_prod_e2e_keeps_the_alert_token_away_from_the_tests(self):
  # The end-to-end job runs the Go modules the client links; the Telegram
  # token reaches only the job that reads the result and runs none of it.
  text=(ROOT/'.github/workflows/prod-e2e.yml').read_text()
  jobs={j.split(':',1)[0]:j for j in re.split(r'\n  (?=[\w-]+:\n)','\n'+text.split('\njobs:\n',1)[1]) if j.strip()}
  self.assertEqual(set(jobs),{'e2e','notify'})
  e2e,notify=jobs['e2e'],jobs['notify']
  self.assertNotIn('secrets.',e2e)
  self.assertIn('go test',e2e)
  self.assertIn('cache: false',e2e)
  self.assertIn('secrets.TELEGRAM_BOT_TOKEN',notify)
  for code in ['actions/checkout','setup-go','go test','go run','id-token']:
   self.assertNotIn(code,notify)
  self.assertIn('needs:\n    - e2e\n',notify)
  self.assertIn('OUTCOME: ${{ needs.e2e.result }}',notify)
 def test_windows_e2e_checks_the_installed_runner_guard(self):
  text=(ROOT/'.github/workflows/windows-e2e.yml').read_text()
  step=text.split('- name: The installed runner guard is this revision\'s\n',1)[1].split('    - ',1)[0]
  self.assertIn('scripts/release/whp-runner-guard.ps1',step)
  self.assertIn('exit 1',step)
  # git on Windows checks the file out with CRLF: comparing raw bytes failed
  # every job against a copy installed with LF.
  self.assertIn('-replace "`r`n", "`n"',step)
  self.assertNotIn('Get-FileHash',step)
  self.assertLess(text.index('The installed runner guard is this revision'),text.index('actions/setup-go'))
 def test_release_reaches_no_cloud_runner(self):
  # The per-run Windows runner (and its cloud role) left with WSL: no job of
  # a release asks for an OIDC token or the environment that held the role.
  text=(ROOT/'.github/workflows/release.yml').read_text()
  self.assertNotIn('id-token: write',text)
  self.assertNotIn('windows-runner',text)
 def test_artifacts_download_outside_the_checkout(self):
  # Any job of a run (the self-hosted KVM jobs included) can upload an
  # artifact of the run again. Downloaded over the checkout, it could replace
  # the scripts that then verify it and sign the release. Every download goes
  # to a directory of its own under the runner's temp directory, which no
  # checkout contains, and only checked files are copied into place.
  found=0
  for path in sorted((ROOT/'.github/workflows').glob('*.yml')):
   text=path.read_text()
   for step in re.findall(r'(?m)^(    - (?:name: .*\n      )?uses: actions/download-artifact@.*\n(?:      .*\n)*)',text):
    found+=1
    with self.subTest(workflow=path.name,step=step):
     paths=re.findall(r'(?m)^        path: (.*)$',step)
     self.assertEqual(len(paths),1,'a download names its directory')
     self.assertRegex(paths[0],r'^\$\{\{ runner\.temp \}\}/artifacts/[a-z0-9-]+$')
     self.assertNotRegex(step,r'(?m)^        path: \.?/?$')
   # A job never downloads two artifacts into one directory.
   for job in re.split(r'\n  (?=[\w-]+:\n)',text.split('\njobs:\n',1)[1]):
    dirs=re.findall(r'(?m)^        path: (\$\{\{ runner\.temp \}\}/artifacts/\S+)$',job)
    self.assertEqual(len(dirs),len(set(dirs)),job.split(':',1)[0])
  self.assertGreaterEqual(found,11)
  # The scripts never take an artifact from the checkout either.
  for name in ['release.yml','validate.yml','promote.yml']:
   text=(ROOT/'.github/workflows'/name).read_text()
   self.assertNotIn('cp -p artifacts/',text)
   self.assertNotIn('verify "$KERNEL_LINUX" kernel-linux.tar.gz',text)
 def test_benchmark_regressions_extract_package_archive(self):
  import importlib.util, io, tarfile
  spec=importlib.util.spec_from_file_location('bench_reg',ROOT/'scripts/benchmark-regressions.py')
  mod=importlib.util.module_from_spec(spec);spec.loader.exec_module(mod)
  with tempfile.TemporaryDirectory() as d:
   good=Path(d)/'good.tar.gz';bad=Path(d)/'bad.tar.gz'
   with tarfile.open(good,'w:gz') as tf:
    data=b'hello'
    info=tarfile.TarInfo('usr/bin/app');info.size=len(data);info.mode=0o755
    tf.addfile(info,io.BytesIO(data))
   with tarfile.open(bad,'w:gz') as tf:
    data=b'nope'
    info=tarfile.TarInfo('../escape');info.size=len(data)
    tf.addfile(info,io.BytesIO(data))
   out1=Path(d)/'out1';out1.mkdir()
   mod.extract_package_archive(good,out1)
   self.assertEqual((out1/'usr/bin/app').read_bytes(),b'hello')
   out2=Path(d)/'out2';out2.mkdir()
   with self.assertRaisesRegex(RuntimeError,'escapes rootfs'):
    mod.extract_package_archive(bad,out2)
   # Also verify the pre-3.12 fallback path without data_filter.
   orig_hasattr=mod.tarfile
   class LegacyTarModule:
    open=staticmethod(tarfile.open)
   mod.tarfile=LegacyTarModule
   try:
    out3=Path(d)/'out3';out3.mkdir()
    mod.extract_package_archive(good,out3)
    self.assertEqual((out3/'usr/bin/app').read_bytes(),b'hello')
    out4=Path(d)/'out4';out4.mkdir()
    with self.assertRaisesRegex(RuntimeError,'escapes rootfs'):
     mod.extract_package_archive(bad,out4)
   finally:
    mod.tarfile=orig_hasattr
 def test_verify_ci_jobs(self):
  # Pin the two-tier verification suite wiring across all 3 RC runners,
  # nightly, ARM64 E2E, Windows E2E, and PR CI.
  release=(ROOT/'.github/workflows/release.yml').read_text()
  verify_rc_linux=release.split('\n  verify-candidate-linux:\n',1)[1].split('\n  verify-candidate-linux-arm64:\n',1)[0]
  verify_rc_arm64=release.split('\n  verify-candidate-linux-arm64:\n',1)[1].split('\n  verify-candidate-windows:\n',1)[0]
  verify_rc_win=release.split('\n  verify-candidate-windows:\n',1)[1]
  other_workflows='\n'.join(
   p.read_text() for p in sorted((ROOT/'.github/workflows').glob('*.yml')) if p.name!='release.yml'
  )
  for name,body,runner,conc in [
   ('verify-candidate-linux',verify_rc_linux,'runs-on: ubuntu-24.04',None),
   ('verify-candidate-linux-arm64',verify_rc_arm64,'- kvm-arm64','release-verify-arm64-${{ inputs.version }}'),
   ('verify-candidate-windows',verify_rc_win,'- whp','release-verify-windows-${{ inputs.version }}'),
  ]:
   with self.subTest(job=name):
    self.assertIn(runner,body)
    needs_block=re.search(r'(?m)^    needs:\n((?:    - \S+\n)+)',body).group(1)
    self.assertEqual(needs_block,'    - inputs\n    - assemble\n')
    job_header=body.split('    steps:\n',1)[0]
    self.assertNotRegex(job_header,r'(?m)^    continue-on-error:')
    self.assertNotRegex(job_header,r'(?m)^    if:')
    self.assertIn('cache: false',body)
    self.assertNotIn('secrets.',body)
    self.assertIn('path: ${{ runner.temp }}/artifacts/release-candidate',body)
    self.assertIn('full-suite.py',body)
    self.assertIn('--profile full',body)
    if conc:
     self.assertIn(f'group: {conc}',body)
     self.assertIn('cancel-in-progress: false',body)
     # Release verify concurrency groups must not collide with nightly/main
     # E2E workflows, or a main push could cancel a queued release candidate.
     self.assertNotIn(conc,other_workflows)
     self.assertNotIn('group: linux-arm64-kvm-runner',body)
     self.assertNotIn('group: windows-whp-runner',body)
  # Promotion depends on all verify-candidate-* jobs because none sets
  # continue-on-error and candidate.authorize() refuses any release.yml run
  # whose overall conclusion is not 'success' (e.g. failure or cancelled).
  spec=importlib.util.spec_from_file_location('candidate_gate',ROOT/'scripts/release/candidate.py')
  cand=importlib.util.module_from_spec(spec);spec.loader.exec_module(cand)
  for component,prefix in (('cli','jerboa'),('daemon','jerboad')):
   copied=re.findall(rf'payload[/\\]{component}[/\\][^/\\\s]+[/\\]{prefix}-([a-z0-9-]+?)(?:\.exe)?["\'\s]',
                     verify_rc_linux+'\n'+verify_rc_arm64+'\n'+verify_rc_win)
   self.assertTrue(copied,f'no {component} payload copies found in verify-candidate-* jobs')
   for plat in copied:
    self.assertIn(plat,cand.REQUIRED[component])
  for bad_conclusion in ('failure','cancelled'):
   with self.subTest(conclusion=bad_conclusion):
    orig_api=cand.api
    orig_env=dict(os.environ)
    try:
     cand.api=lambda _p,c=bad_conclusion:{'path':'.github/workflows/release.yml','event':'workflow_dispatch','conclusion':c,'head_branch':'main','head_sha':'a'*40}
     os.environ.update({'CANDIDATE_RUN':'12345','GITHUB_REPOSITORY':'JerboaVM/jerboa','MACOS_EVIDENCE':'https://example.com/report'})
     with self.assertRaisesRegex(ValueError,'requires a successful candidate'):
      cand.authorize()
    finally:
     cand.api=orig_api
     os.environ.clear();os.environ.update(orig_env)
  arm64_e2e=(ROOT/'.github/workflows/linux-arm64-e2e.yml').read_text()
  self.assertIn('--profile full',arm64_e2e)
  # That runner has no gh: with REQUIRE_PROVENANCE the job fails before any test.
  self.assertNotIn('REQUIRE_PROVENANCE',arm64_e2e)
  self.assertIn("JERBOA_VERIFY_NO_DOCKER: '1'",arm64_e2e)
  nightly=(ROOT/'.github/workflows/nightly.yml').read_text()
  verify_nightly=nightly.split('\n  verify-full-linux:\n',1)[1].split('\n  report:\n',1)[0]
  self.assertIn('runs-on: ubuntu-24.04',verify_nightly)
  self.assertIn('--profile full',verify_nightly)
  report_job=nightly.split('\n  report:\n',1)[1]
  self.assertIn('- verify-full-linux',report_job)
  validate=(ROOT/'.github/workflows/validate.yml').read_text()
  self.assertIn('--profile quick',validate)
  self.assertIn('python3 -m unittest discover -s scripts/verify -p "test_*.py"',validate)
if __name__=='__main__':unittest.main()
