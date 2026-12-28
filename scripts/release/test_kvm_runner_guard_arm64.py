"""The ARM64 KVM runner's job-started hook lets only main's listed workflows in."""
import importlib.util
import re
import shutil
import tempfile
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
SPEC = importlib.util.spec_from_file_location('arm64_guard', HERE / 'kvm-runner-guard-arm64.py')
G = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(G)
REPO = 'JerboaVM/jerboa'


class Arm64KvmGuardTests(unittest.TestCase):
    def job(self, repo=REPO, workflow='linux-arm64-e2e.yml', event='push', ref='refs/heads/main', workflow_at=None, **extra):
        at = ref if workflow_at is None else workflow_at
        return {
            'GITHUB_REPOSITORY': repo,
            'GITHUB_EVENT_NAME': event,
            'GITHUB_REF': ref,
            'GITHUB_WORKFLOW_REF': f'{repo}/.github/workflows/{workflow}@{at}',
            **extra,
        }

    def test_main_jobs_of_the_listed_workflows_run(self):
        for event in ['push', 'schedule', 'workflow_dispatch']:
            with self.subTest(event=event):
                self.assertIsNone(G.check(self.job(event=event)))
        self.assertIsNone(G.check(self.job(workflow='release.yml', event='workflow_dispatch')))

    def test_pull_requests_never_run(self):
        for event in ['pull_request', 'pull_request_target', 'pull_request_review', 'issue_comment', 'workflow_run']:
            with self.subTest(event=event):
                reason = G.check(self.job(event=event, ref='refs/pull/1/merge'))
                self.assertIsNotNone(reason)
                self.assertIn('event', reason)

    def test_branches_tags_and_other_workflow_refs_are_refused(self):
        for ref in ['refs/heads/feature', 'refs/heads/main-x', 'refs/tags/v1.0.0', 'refs/heads/Main', '']:
            with self.subTest(ref=ref):
                reason = G.check(self.job(ref=ref))
                self.assertIsNotNone(reason)
                self.assertIn('only on refs/heads/main', reason)
        reason = G.check(self.job(workflow_at='refs/heads/feature'))
        self.assertIsNotNone(reason)
        self.assertIn('only on refs/heads/main', reason)
        env = self.job()
        env['GITHUB_WORKFLOW_REF'] = f'{REPO}/.github/workflows/linux-arm64-e2e.yml'
        self.assertIn('only on refs/heads/main', G.check(env))

    def test_unlisted_workflows_and_repositories_are_refused(self):
        for env in [
            self.job(workflow='added.yml'),
            self.job(workflow='main.yml'),
            self.job(repo='someone/jerboa'),
            {**self.job(repo='someone/jerboa'), 'GITHUB_WORKFLOW_REF': f'{REPO}/.github/workflows/linux-arm64-e2e.yml@refs/heads/main'},
        ]:
            reason = G.check(env)
            self.assertIsNotNone(reason)
            self.assertIn('may not use this runner', reason)
        self.assertIn('event', G.check({}))

    def test_check_installed_compares_both_files(self):
        # Fail closed when hook env var is missing, empty, or not a .sh launcher.
        self.assertEqual(G.check_installed({}, HERE), 1)
        self.assertEqual(G.check_installed({'ACTIONS_RUNNER_HOOK_JOB_STARTED': '  '}, HERE), 1)
        self.assertEqual(G.check_installed({'ACTIONS_RUNNER_HOOK_JOB_STARTED': '/tmp/guard.py'}, HERE), 1)
        with tempfile.TemporaryDirectory() as d:
            dst = Path(d)
            sh_dst = dst / 'jerboa-arm64-kvm-runner-guard.sh'
            py_dst = dst / 'jerboa-arm64-kvm-runner-guard'
            self.assertEqual(G.check_installed({'ACTIONS_RUNNER_HOOK_JOB_STARTED': str(sh_dst)}, HERE), 1)
            shutil.copyfile(HERE / 'kvm-runner-guard-arm64.sh', sh_dst)
            self.assertEqual(G.check_installed({'ACTIONS_RUNNER_HOOK_JOB_STARTED': str(sh_dst)}, HERE), 1)
            shutil.copyfile(HERE / 'kvm-runner-guard-arm64.py', py_dst)
            self.assertEqual(G.check_installed({'ACTIONS_RUNNER_HOOK_JOB_STARTED': str(sh_dst)}, HERE), 0)
            py_dst.write_text('# stale\n')
            self.assertEqual(G.check_installed({'ACTIONS_RUNNER_HOOK_JOB_STARTED': str(sh_dst)}, HERE), 1)

    def test_default_workflows_cover_every_arm64_kvm_workflow(self):
        defaults = G.DEFAULT_WORKFLOWS.split()
        workflows = HERE.parents[1] / '.github/workflows'
        arm64_wf = {
            p.name
            for p in workflows.glob('*.yml')
            if re.search(r'\n    - kvm-arm64\n|, kvm-arm64\]', p.read_text())
        }
        mine = {d.rsplit('/', 1)[1] for d in defaults if d.startswith(f'{REPO}/.github/workflows/')}
        self.assertEqual(mine, arm64_wf)


if __name__ == '__main__':
    unittest.main()
