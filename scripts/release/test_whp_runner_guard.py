"""The WHP runner's job-started hook lets only main's listed workflows in."""
import os
import re
import shutil
import subprocess
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
GUARD = HERE / 'whp-runner-guard.ps1'
REPO = 'JerboaVM/jerboa'
PWSH = shutil.which('pwsh')


@unittest.skipIf(PWSH is None and not os.environ.get('CI'), 'pwsh is not installed (CI always runs this)')
class WhpGuardTests(unittest.TestCase):
    def run_guard(self, **env):
        base = {k: v for k, v in os.environ.items() if not k.startswith(('GITHUB_', 'JERBOA_WHP_'))}
        # The runner starts a .ps1 hook with pwsh and the script's path.
        return subprocess.run([PWSH, '-NoProfile', '-NonInteractive', '-File', str(GUARD)],
                              capture_output=True, text=True, env={**base, **env})

    def job(self, repo=REPO, workflow='windows-e2e.yml', event='push', ref='refs/heads/main', workflow_at=None, **extra):
        at = ref if workflow_at is None else workflow_at
        return {'GITHUB_REPOSITORY': repo, 'GITHUB_EVENT_NAME': event, 'GITHUB_REF': ref,
                'GITHUB_WORKFLOW_REF': f'{repo}/.github/workflows/{workflow}@{at}', **extra}

    def assert_allowed(self, env):
        r = self.run_guard(**env)
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn('job allowed', r.stdout)

    def assert_refused(self, env, why):
        r = self.run_guard(**env)
        self.assertEqual(r.returncode, 1, r.stdout)
        self.assertIn('::error::WHP runner guard refused this job', r.stderr)
        self.assertRegex(r.stderr, why)

    def test_main_jobs_of_the_listed_workflows_run(self):
        for event in ['push', 'schedule', 'workflow_dispatch']:
            with self.subTest(event=event):
                self.assert_allowed(self.job(event=event))
        self.assert_allowed(self.job(REPO, 'release.yml', 'workflow_dispatch'))
        self.assert_allowed(self.job('JerboaVM/Spark', 'hardware.yml', 'workflow_dispatch'))

    def test_pull_requests_never_run(self):
        for event in ['pull_request', 'pull_request_target', 'pull_request_review', 'issue_comment', 'workflow_run']:
            with self.subTest(event=event):
                self.assert_refused(self.job(event=event, ref='refs/pull/1/merge'), 'event')

    def test_branches_tags_and_other_workflow_refs_are_refused(self):
        for ref in ['refs/heads/feature', 'refs/heads/main-x', 'refs/tags/v1.0.0', 'refs/heads/Main', '']:
            with self.subTest(ref=ref):
                self.assert_refused(self.job(ref=ref), 'only on refs/heads/main')
        # The workflow file must be main's too, not only the ref.
        self.assert_refused(self.job(workflow_at='refs/heads/feature'), 'only on refs/heads/main')
        env = self.job()
        env['GITHUB_WORKFLOW_REF'] = f'{REPO}/.github/workflows/windows-e2e.yml'
        self.assert_refused(env, 'only on refs/heads/main')

    def test_unlisted_workflows_and_repositories_are_refused(self):
        self.assert_refused(self.job(workflow='added.yml'), 'may not use this runner')
        self.assert_refused(self.job(workflow='Windows-E2E.yml'), 'may not use this runner')
        self.assert_refused(self.job(repo='someone/jerboa'), 'may not use this runner')
        # A workflow of another repository than the one running the job.
        env = self.job(repo='someone/jerboa')
        env['GITHUB_WORKFLOW_REF'] = f'{REPO}/.github/workflows/windows-e2e.yml@refs/heads/main'
        self.assert_refused(env, 'may not use this runner')
        self.assert_refused(self.job(workflow='main.yml'), 'may not use this runner')
        self.assert_refused({}, 'event')

    def test_settings_on_the_runner_replace_the_defaults(self):
        self.assert_refused(self.job(JERBOA_WHP_WORKFLOWS='JerboaVM/Spark/.github/workflows/hardware.yml'),
                            'may not use this runner')
        self.assert_allowed(self.job(workflow='other.yml', JERBOA_WHP_WORKFLOWS=f'{REPO}/.github/workflows/other.yml'))
        self.assert_refused(self.job(JERBOA_WHP_EVENTS='schedule'), 'event')


class WhpGuardCoverageTests(unittest.TestCase):
    def test_default_workflows_cover_every_whp_workflow_of_this_repository(self):
        text = GUARD.read_text()
        defaults = re.search(r"\$DefaultWorkflows = '([^']*)'", text).group(1).split()
        workflows = HERE.parents[1] / '.github/workflows'
        whp = {p.name for p in workflows.glob('*.yml') if re.search(r'\n    - whp\n|, whp\]', p.read_text())}
        mine = {d.rsplit('/', 1)[1] for d in defaults if d.startswith(f'{REPO}/.github/workflows/')}
        self.assertEqual(mine, whp)


if __name__ == '__main__':
    unittest.main()
