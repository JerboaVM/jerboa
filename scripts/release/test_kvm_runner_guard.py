"""The KVM runner's job-started hook refuses fork and unlisted jobs."""
import importlib.util,json,re,tempfile,unittest
from pathlib import Path
HERE=Path(__file__).resolve().parent
spec=importlib.util.spec_from_file_location('guard',HERE/'kvm-runner-guard.py')
g=importlib.util.module_from_spec(spec);spec.loader.exec_module(g)
REPO='JerboaVM/jerboa'
BASE,HEAD='a'*40,'b'*40
def approved(repo,run_id):
    return [{'state':'approved','environments':[{'name':'kvm'}]}]
def nothing(repo,base,head):
    return ['internal/vm/firecracker.go','docs/x.md']

class GuardTests(unittest.TestCase):
    def setUp(self):
        self.tmp=tempfile.TemporaryDirectory();self.addCleanup(self.tmp.cleanup)

    def env(self,event_name='pull_request',event=None,workflow='main.yml',ref=None,**extra):
        path=Path(self.tmp.name)/'event.json'
        path.write_text(json.dumps(event if event is not None else {}))
        if ref is None:ref='refs/pull/1/merge' if event_name.startswith('pull_request') else 'refs/heads/main'
        return {'JERBOA_KVM_REPOSITORY':REPO,'GITHUB_REPOSITORY':REPO,'GITHUB_EVENT_NAME':event_name,'GITHUB_REF':ref,
                'GITHUB_WORKFLOW_REF':f'{REPO}/.github/workflows/{workflow}@{ref}','GITHUB_EVENT_PATH':str(path),
                'GITHUB_RUN_ID':'42',**extra}

    def pr(self,head):
        return {'pull_request':{'head':{'repo':{'full_name':head} if head else None,'sha':HEAD},'base':{'repo':{'full_name':REPO},'sha':BASE}}}

    def test_same_repository_jobs_run(self):
        self.assertIsNone(g.refusal(self.env(event=self.pr(REPO)),approved,changed_files=nothing))
        for event_name,workflow in [('push','main.yml'),('workflow_dispatch','release.yml'),('schedule','nightly.yml')]:
            with self.subTest(event=event_name):
                self.assertIsNone(g.refusal(self.env(event_name,{},workflow)))

    def test_unreviewed_events_run_only_on_main(self):
        # A push, dispatch or schedule waits for no review (nightly.yml has
        # no kvm environment) and a dispatch picks any ref.
        for event_name,workflow in [('push','main.yml'),('workflow_dispatch','nightly.yml'),('workflow_dispatch','release.yml'),('schedule','nightly.yml')]:
            for ref in ['refs/heads/feature','refs/heads/main-x','refs/tags/v1.0.0','refs/pull/1/merge','']:
                with self.subTest(event=event_name,ref=ref):
                    self.assertRegex(g.refusal(self.env(event_name,{},workflow,ref=ref)),'only on refs/heads/main')
        # The workflow file must be main's too, not only the ref.
        env=self.env('workflow_dispatch',{},'nightly.yml')
        env['GITHUB_WORKFLOW_REF']=f'{REPO}/.github/workflows/nightly.yml@refs/heads/feature'
        self.assertRegex(g.refusal(env),'only on refs/heads/main')
        env['GITHUB_WORKFLOW_REF']=f'{REPO}/.github/workflows/nightly.yml'
        self.assertRegex(g.refusal(env),'only on refs/heads/main')
        # Pull requests of this repository keep running from their own ref:
        # their jobs wait for the kvm environment's review.
        self.assertIsNone(g.refusal(self.env(event=self.pr(REPO),ref='refs/pull/7/merge'),approved,changed_files=nothing))

    def test_same_repository_pull_requests_need_the_recorded_review(self):
        # The pull request's own workflow files may lack `environment: kvm`:
        # what counts is the approval GitHub holds for the run.
        asked=[]
        def approvals(repo,run_id):
            asked.append((repo,run_id));return []
        self.assertRegex(g.refusal(self.env(event=self.pr(REPO)),approvals,changed_files=nothing),"no approved deployment to the 'kvm'")
        self.assertEqual(asked,[(REPO,'42')])
        for found in [[{'state':'rejected','environments':[{'name':'kvm'}]}],
                      [{'state':'approved','environments':[{'name':'release'}]}],
                      [{'state':'approved','environments':[]}],[None],[{}]]:
            with self.subTest(found=found):
                self.assertRegex(g.refusal(self.env(event=self.pr(REPO)),lambda r,i,f=found:f,changed_files=nothing),'no approved deployment')
        # Asking fails closed.
        def broken(repo,run_id):raise OSError('network is unreachable')
        self.assertRegex(g.refusal(self.env(event=self.pr(REPO)),broken,changed_files=nothing),'cannot read the environment approvals')
        self.assertRegex(g.refusal(self.env(event=self.pr(REPO),GITHUB_RUN_ID=''),approved,changed_files=nothing),'GITHUB_RUN_ID')
        self.assertRegex(g.refusal(self.env(event=self.pr(REPO),GITHUB_RUN_ID='1/../2'),approved,changed_files=nothing),'GITHUB_RUN_ID')
        # The environment can be named on the runner.
        other=lambda r,i:[{'state':'approved','environments':[{'name':'kvm-review'}]}]
        self.assertIsNone(g.refusal(self.env(event=self.pr(REPO),JERBOA_KVM_ENVIRONMENT='kvm-review'),other,changed_files=nothing))
        self.assertRegex(g.refusal(self.env(event=self.pr(REPO)),other,changed_files=nothing),'no approved deployment')
        # Jobs that are not pull requests never ask.
        self.assertIsNone(g.refusal(self.env('push',{}),broken))

    def test_fork_pull_requests_are_refused(self):
        for head in ['someone/jerboa',None]:
            with self.subTest(head=head):
                self.assertRegex(g.refusal(self.env(event=self.pr(head))),'pull request from')
        # Review events of a fork's pull request run its workflow files too.
        self.assertRegex(g.refusal(self.env('pull_request_review',self.pr('someone/jerboa'),JERBOA_KVM_EVENTS='pull_request_review')),'pull request from')

    def test_unlisted_workflows_events_and_repositories_are_refused(self):
        self.assertRegex(g.refusal(self.env(event=self.pr(REPO),workflow='added-by-pr.yml'),changed_files=nothing),'workflow')
        env=self.env(event=self.pr(REPO));env['GITHUB_WORKFLOW_REF']='someone/jerboa/.github/workflows/main.yml@refs/heads/x'
        self.assertRegex(g.refusal(env),'workflow')
        for event_name in ['pull_request_target','issue_comment','workflow_run']:
            with self.subTest(event=event_name):
                self.assertRegex(g.refusal(self.env(event_name,{})),'event')
        self.assertRegex(g.refusal(self.env(GITHUB_REPOSITORY='someone/jerboa')),'repository')
        self.assertRegex(g.refusal(self.env(JERBOA_KVM_REPOSITORY='')),'not configured')

    def test_pull_requests_that_change_the_runner_rules_are_refused(self):
        # An approval is for the run, not for one job: a branch could add a
        # job that only asks for it and make its real KVM job wait for that
        # one. So a pull request that changes the workflow files or the
        # guards never runs here, approved or not.
        asked=[]
        for changed in (['.github/workflows/validate.yml'],['.github/workflows/new.yml','internal/x.go'],
                        ['scripts/release/kvm-runner-guard.py'],['scripts/release/kvm-runner-guard.sh'],
                        ['scripts/release/whp-runner-guard.ps1']):
            def files(repo,base,head,c=changed):
                asked.append((repo,base,head));return c
            with self.subTest(changed=changed):
                self.assertRegex(g.refusal(self.env(event=self.pr(REPO)),approved,changed_files=files),
                                 'which decide who runs here; its KVM jobs run on main after the merge')
        self.assertEqual(set(asked),{(REPO,BASE,HEAD)})
        # Other changes under .github/ or scripts/release/ are tested here.
        for changed in (['.github/actions/x/action.yml'],['scripts/release/candidate.py'],['.github/CODEOWNERS']):
            with self.subTest(changed=changed):
                self.assertIsNone(g.refusal(self.env(event=self.pr(REPO)),approved,changed_files=lambda r,b,h,c=changed:c))
        # Asking fails closed, and so does an event without both commits.
        def broken(repo,base,head):raise OSError('network is unreachable')
        self.assertRegex(g.refusal(self.env(event=self.pr(REPO)),approved,changed_files=broken),'cannot read the changes')
        for side in ('base','head'):
            event=self.pr(REPO);event['pull_request'][side]['sha']='main'
            with self.subTest(side=side):
                self.assertRegex(g.refusal(self.env(event=event),approved,changed_files=nothing),'no base and head commit')

    def test_changed_files_come_from_the_comparison_of_the_event_commits(self):
        asked=[]
        def get(path):
            asked.append(path)
            return {'files':[{'filename':'internal/a.go'},{'filename':'b.yml','previous_filename':'.github/workflows/b.yml'},'junk',{}]}
        self.assertEqual(g.fetch_changed_files(REPO,BASE,HEAD,get),['internal/a.go','b.yml','.github/workflows/b.yml'])
        self.assertEqual(asked,[f'/repos/{REPO}/compare/{BASE}...{HEAD}'])
        # A list GitHub may have cut, or an answer that is not a comparison, is no answer.
        with self.assertRaisesRegex(ValueError,'more than GitHub lists'):
            g.fetch_changed_files(REPO,BASE,HEAD,lambda p:{'files':[{'filename':f'f{i}'} for i in range(g.COMPARE_FILE_LIMIT)]})
        for answer in ({'message':'Not Found'},[],{'files':None}):
            with self.subTest(answer=answer),self.assertRaisesRegex(ValueError,'unexpected comparison'):
                g.fetch_changed_files(REPO,BASE,HEAD,lambda p,a=answer:a)

    def test_runner_token_is_sent_and_never_shown(self):
        import io,os
        from unittest import mock
        seen=[]
        def urlopen(req,timeout):
            seen.append(req.get_header('Authorization'));return io.BytesIO(b'[]')
        secret='github_pat_'+'x'*20
        with mock.patch.object(g.urllib.request,'urlopen',urlopen):
            with mock.patch.dict(os.environ,{'JERBOA_KVM_GITHUB_TOKEN':secret}):
                g.github_get('/x')
            with mock.patch.dict(os.environ,{'JERBOA_KVM_GITHUB_TOKEN':''}):
                g.github_get('/x')
        self.assertEqual(seen,[f'Bearer {secret}',None])
        # A failed call reports the error without the token.
        def fail(req,timeout):
            raise g.urllib.error.HTTPError(req.full_url,401,'Unauthorized',{},None)
        with mock.patch.object(g.urllib.request,'urlopen',fail),mock.patch.dict(os.environ,{'JERBOA_KVM_GITHUB_TOKEN':secret}):
            reason=g.refusal(self.env(event=self.pr(REPO)))
        self.assertRegex(reason,'cannot read the changes of the pull request: HTTP Error 401')
        self.assertNotIn(secret,reason)

    def test_runner_paths_match_the_scope_selection(self):
        spec=importlib.util.spec_from_file_location('scope',HERE/'ci-select.py')
        scope=importlib.util.module_from_spec(spec);spec.loader.exec_module(scope)
        self.assertEqual(scope.RUNNER_PATHS,g.RUNNER_PATHS)

    def test_approvals_are_asked_of_the_run_and_retried_while_empty(self):
        import io
        from unittest import mock
        answers=[b'[]',b'[]',b'[{"state":"approved","environments":[{"name":"kvm"}]}]']
        urls=[]
        def urlopen(req,timeout):
            urls.append(req.full_url);return io.BytesIO(answers[len(urls)-1])
        with mock.patch.object(g.urllib.request,'urlopen',urlopen),mock.patch.object(g.time,'sleep'):
            self.assertEqual(g.fetch_approvals(REPO,'42'),[{'state':'approved','environments':[{'name':'kvm'}]}])
        self.assertEqual(urls,[f'https://api.github.com/repos/{REPO}/actions/runs/42/approvals']*3)
        # An answer that is not a list (an API error) is no approval.
        with mock.patch.object(g.urllib.request,'urlopen',lambda req,timeout:io.BytesIO(b'{"message":"API rate limit exceeded"}')):
            self.assertRegex(g.refusal(self.env(event=self.pr(REPO)),changed_files=nothing),'cannot read the environment approvals')

    def test_unreadable_payload_fails_closed(self):
        env=self.env(event=self.pr(REPO));Path(env['GITHUB_EVENT_PATH']).write_text('{')
        self.assertRegex(g.refusal(env),'payload')
        del env['GITHUB_EVENT_PATH']
        self.assertRegex(g.refusal(env),'payload')

    def install(self):
        """Both files as the runner holds them: the guard and its .sh launcher."""
        guard=Path(self.tmp.name)/'hook';guard.write_bytes((HERE/'kvm-runner-guard.py').read_bytes())
        launcher=Path(self.tmp.name)/'hook.sh';launcher.write_bytes((HERE/'kvm-runner-guard.sh').read_bytes())
        return guard,launcher

    def test_installed_copy_is_compared_with_the_checkout(self):
        current=HERE/'kvm-runner-guard.py'
        guard,launcher=self.install()
        env={'ACTIONS_RUNNER_HOOK_JOB_STARTED':str(launcher)}
        self.assertEqual(g.installed(env,current)[0],'ok')
        guard.write_bytes(current.read_bytes()+b'# older\n')
        state,message=g.installed(env,current)
        self.assertEqual(state,'stale');self.assertIn(str(guard),message);self.assertIn('kvm-runner-guard.py',message)
        guard,launcher=self.install();launcher.write_bytes(b'#!/bin/sh\n')
        state,message=g.installed(env,current)
        self.assertEqual(state,'stale');self.assertIn('kvm-runner-guard.sh',message)
        guard,launcher=self.install();guard.unlink()
        self.assertEqual(g.installed(env,current)[0],'stale')
        # The runner refuses a hook without one of its extensions.
        guard,launcher=self.install()
        state,message=g.installed({'ACTIONS_RUNNER_HOOK_JOB_STARTED':str(guard)},current)
        self.assertEqual(state,'stale');self.assertIn('.sh',message)
        # A runner that does not show the variable to steps cannot be checked.
        state,message=g.installed({},current)
        self.assertEqual(state,'unknown');self.assertIn('ACTIONS_RUNNER_HOOK_JOB_STARTED',message)

    def test_check_installed_fails_only_on_a_stale_copy(self):
        import os,subprocess,sys
        current=HERE/'kvm-runner-guard.py'
        def run(**extra):
            env={k:v for k,v in os.environ.items() if k!='ACTIONS_RUNNER_HOOK_JOB_STARTED'}
            return subprocess.run([sys.executable,str(current),'check-installed'],capture_output=True,text=True,env={**env,**extra})
        r=run();self.assertEqual(r.returncode,0);self.assertIn('::warning::',r.stdout)
        guard,launcher=self.install()
        r=run(ACTIONS_RUNNER_HOOK_JOB_STARTED=str(launcher));self.assertEqual(r.returncode,0);self.assertNotIn('::warning::',r.stdout)
        guard.write_bytes(b'#!/bin/sh\n')
        r=run(ACTIONS_RUNNER_HOOK_JOB_STARTED=str(launcher));self.assertEqual(r.returncode,1);self.assertIn('::error::',r.stderr)

    def test_launcher_runs_the_guard_next_to_it_the_way_the_runner_does(self):
        import os,subprocess
        guard,launcher=self.install()
        # The runner starts a .sh hook with bash and the path as its argument.
        env={k:v for k,v in os.environ.items() if not k.startswith(('GITHUB_','JERBOA_KVM_'))}
        r=subprocess.run(['bash','-e',str(launcher)],capture_output=True,text=True,env=env)
        self.assertEqual(r.returncode,1);self.assertIn('JERBOA_KVM_REPOSITORY is not configured',r.stderr)
        r=subprocess.run(['bash','-e',str(launcher)],capture_output=True,text=True,env={**env,**self.env(event_name='push')})
        self.assertEqual(r.returncode,0,r.stderr);self.assertIn('job allowed',r.stdout)

    def test_default_workflows_cover_every_kvm_workflow(self):
        # Callers of a reusable workflow are what GITHUB_WORKFLOW_REF names.
        workflows=HERE.parents[1]/'.github/workflows'
        kvm={p.name for p in workflows.glob('*.yml') if 'self-hosted' in p.read_text() and re.search(r'(?m)^\s*- kvm\s*$|\[self-hosted, linux, kvm\]',p.read_text())}
        callers={p.name for p in workflows.glob('*.yml') if any(f'uses: ./.github/workflows/{k}' in p.read_text() for k in kvm)}
        top={k for k in kvm if 'workflow_call' not in (workflows/k).read_text().split('jobs:',1)[0]}
        self.assertEqual(top|callers,set(g.DEFAULT_WORKFLOWS.split()))

if __name__=='__main__':unittest.main()
