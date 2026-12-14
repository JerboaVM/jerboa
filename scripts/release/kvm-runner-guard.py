#!/usr/bin/env python3
"""Job-started hook for the self-hosted KVM runner: refuse jobs it must not run.

The `if:` guards and `environment: kvm` on the KVM jobs live in workflow files
that a pull request supplies itself, so a fork pull request can drop them or
add a workflow of its own naming the runner's labels. This hook runs on the
runner before any step of a job, from a copy the runner owner installed, so a
pull request cannot change it. A non-zero exit fails the job before its steps
run.

Jobs not started by a pull request (push, workflow_dispatch, schedule) wait
for no review: nightly.yml's KVM jobs have no `environment: kvm`, so that the
scheduled run does not wait for a person, and anyone who can dispatch a
workflow picks its ref. Those jobs therefore run only for refs/heads/main,
whose changes were reviewed; a branch is tested on this runner through its
pull request, which waits for the `kvm` environment's review.

A pull request of this repository also supplies its own workflow files, so
`environment: kvm` on its jobs is no more binding than the `if:` guards: a
branch can drop it, or add a job that only asks for the review and make its
real KVM job wait for that one. The hook therefore lets a pull request job in
only when both hold, as GitHub's REST API reports them:

- the pull request changes nothing that decides which jobs reach this runner
  and under which review (RUNNER_PATHS: the workflow files and the runner
  guards). Its KVM jobs are then main's, every one of them waits for the
  `kvm` review, and the run holds no job the reviewer was not shown. A pull
  request that changes them skips its KVM jobs (ci-select.py) and they run on
  main after the merge;
- the run holds an approved deployment to the `kvm` environment, which only
  that environment's reviewers can grant. The reviewer approves the whole
  revision the run tests: read its full diff before approving.

The hook refuses the job when either does not hold or it cannot tell.

Install (on the runner machine, as root):

  install -o root -g root -m 0755 scripts/release/kvm-runner-guard.py /usr/local/libexec/jerboa-kvm-runner-guard
  install -o root -g root -m 0755 scripts/release/kvm-runner-guard.sh /usr/local/libexec/jerboa-kvm-runner-guard.sh
  # In the runner's .env file (next to its config), then restart the runner service:
  ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/libexec/jerboa-kvm-runner-guard.sh
  JERBOA_KVM_REPOSITORY=JerboaVM/jerboa

The runner refuses a hook whose name does not end in .sh, .ps1 or .js, so the
hook it is given is kvm-runner-guard.sh, which runs this file from the same
directory.

Install from a reviewed revision of main and re-install after changing either
file: the runner never reads them from a checkout. `kvm-runner-guard.py
check-installed`, which the release candidate workflow runs on the runner,
fails when an installed copy differs from the checkout's.

Optional settings in the same .env file:
  JERBOA_KVM_WORKFLOWS    workflow files allowed to run here (default below)
  JERBOA_KVM_EVENTS       triggering events allowed (default below)
  JERBOA_KVM_ENVIRONMENT  environment whose approval a pull request job needs (default below)
  JERBOA_KVM_GITHUB_TOKEN a GitHub token for the API calls above, so that they are not held to
                          the 60 requests an hour GitHub allows each address without one (two
                          runners behind one address share them). Use a fine-grained token with
                          no permissions beyond reading public repositories: jobs on the runner
                          can read the runner's .env. The hook never prints it.
"""
import json
import os
import re
import sys
import time
import urllib.request

DEFAULT_WORKFLOWS = 'main.yml release.yml nightly.yml'
DEFAULT_EVENTS = 'push pull_request workflow_dispatch schedule'
DEFAULT_ENVIRONMENT = 'kvm'
MAIN_REF = 'refs/heads/main'
API = 'https://api.github.com'
# Paths a pull request may not change and still run on this runner; the same
# list as ci-select.py's RUNNER_PATHS.
RUNNER_PATHS = ('.github/workflows/', 'scripts/release/kvm-runner-guard', 'scripts/release/whp-runner-guard')
# GitHub's comparison lists at most this many files: a longer list may be cut.
COMPARE_FILE_LIMIT = 300
SHA = re.compile(r'[0-9a-f]{40}')
INSTALL = ('On the runner, from a reviewed checkout of main, install both files as the header of '
           'scripts/release/kvm-runner-guard.py says, restart the runner service and re-run this job')


def github_get(path):
    """GET a GitHub REST API path, with the runner's token when it has one."""
    headers = {'Accept': 'application/vnd.github+json', 'User-Agent': 'jerboa-kvm-runner-guard'}
    token = os.environ.get('JERBOA_KVM_GITHUB_TOKEN', '').strip()
    if token:
        headers['Authorization'] = f'Bearer {token}'
    # Neither urllib's errors nor ours carry the request headers.
    with urllib.request.urlopen(urllib.request.Request(f'{API}{path}', headers=headers), timeout=15) as resp:
        return json.load(resp)


def fetch_approvals(repo, run_id, get=github_get):
    """The environment approvals of a workflow run, as GitHub lists them.

    The approval that lets a job start can take a moment to show in the API,
    so an empty list is asked for again a few times before it counts."""
    approvals = []
    for attempt in range(3):
        if attempt:
            time.sleep(2)
        approvals = get(f'/repos/{repo}/actions/runs/{run_id}/approvals')
        if not isinstance(approvals, list):
            raise ValueError('unexpected approvals response')
        if approvals:
            break
    return approvals


def fetch_changed_files(repo, base, head, get=github_get):
    """The paths a pull request's head changes since it left its base.

    Both ends are commit SHAs from the event, so the answer is about exactly
    the revision this run tests, whatever was pushed since. A renamed file
    counts under both names."""
    compare = get(f'/repos/{repo}/compare/{base}...{head}')
    files = compare.get('files') if isinstance(compare, dict) else None
    if not isinstance(files, list):
        raise ValueError('unexpected comparison response')
    if len(files) >= COMPARE_FILE_LIMIT:
        raise ValueError(f'the pull request changes {COMPARE_FILE_LIMIT} files or more, more than GitHub lists')
    paths = []
    for f in files:
        for key in ('filename', 'previous_filename'):
            if isinstance(f, dict) and isinstance(f.get(key), str):
                paths.append(f[key])
    return paths


def unchanged_runner_paths(env, event, changed_files):
    """Return why a pull request's changes keep its jobs off this runner, or None."""
    pr = event.get('pull_request') or {}
    base = ((pr.get('base') or {}).get('sha')) or ''
    head = ((pr.get('head') or {}).get('sha')) or ''
    if not (SHA.fullmatch(base) and SHA.fullmatch(head)):
        return 'the event names no base and head commit, so the changes of the pull request cannot be checked'
    try:
        paths = changed_files(env['JERBOA_KVM_REPOSITORY'], base, head)
    except Exception as e:  # any failure to ask is no proof of what changed
        return f'cannot read the changes of the pull request: {e}'
    touched = sorted({p for p in paths if p.startswith(RUNNER_PATHS)})
    if touched:
        return (f'the pull request changes {", ".join(touched)}, which decide who runs here; '
                f'its KVM jobs run on main after the merge')
    return None


def reviewed(env, approvals):
    """Return why a pull request job's run lacks the environment review, or None."""
    environment = env.get('JERBOA_KVM_ENVIRONMENT', DEFAULT_ENVIRONMENT)
    run_id = env.get('GITHUB_RUN_ID', '')
    if not run_id.isdigit():
        return 'GITHUB_RUN_ID is missing, so the environment review cannot be checked'
    try:
        found = approvals(env['JERBOA_KVM_REPOSITORY'], run_id)
    except Exception as e:  # any failure to ask is no proof of review
        return f'cannot read the environment approvals of run {run_id}: {e}'
    for a in found:
        names = [(e or {}).get('name', '') for e in (a or {}).get('environments') or []]
        if (a or {}).get('state') == 'approved' and environment.lower() in (n.lower() for n in names):
            return None
    return (f'run {run_id} has no approved deployment to the {environment!r} environment; '
            f'a pull request job runs here only after that review')


def refusal(env, approvals=fetch_approvals, changed_files=fetch_changed_files):
    """Return why this job must not run on the KVM runner, or None."""
    expected = env.get('JERBOA_KVM_REPOSITORY', '')
    repo = env.get('GITHUB_REPOSITORY', '')
    if not expected:
        return 'JERBOA_KVM_REPOSITORY is not configured on this runner'
    if repo != expected:
        return f'repository {repo!r} is not {expected!r}'
    event_name = env.get('GITHUB_EVENT_NAME', '')
    if event_name not in env.get('JERBOA_KVM_EVENTS', DEFAULT_EVENTS).split():
        return f'event {event_name!r} may not use this runner'
    # owner/repo/.github/workflows/<file>@<ref>: the top-level workflow, also
    # for jobs of a reusable workflow it calls.
    workflow_ref = env.get('GITHUB_WORKFLOW_REF', '')
    path = workflow_ref.split('@', 1)[0]
    prefix = f'{expected}/.github/workflows/'
    allowed = env.get('JERBOA_KVM_WORKFLOWS', DEFAULT_WORKFLOWS).split()
    if not path.startswith(prefix) or path[len(prefix):] not in allowed:
        return f'workflow {workflow_ref!r} may not use this runner'
    try:
        with open(env['GITHUB_EVENT_PATH']) as f:
            event = json.load(f)
    except (KeyError, OSError, ValueError) as e:
        return f'cannot read the event payload: {e}'
    pr = event.get('pull_request')
    if event_name.startswith('pull_request') or pr is not None:
        head = ((pr or {}).get('head') or {}).get('repo') or {}
        # A fork's pull request runs the fork's workflow files.
        if head.get('full_name') != expected:
            return f'pull request from {head.get("full_name")!r}, not from {expected!r}'
        # Its own workflow files may have dropped `environment: kvm` or added
        # jobs: they must be main's, and the review on record with GitHub.
        return unchanged_runner_paths(env, event, changed_files) or reviewed(env, approvals)
    # Anything else runs unreviewed: only main's code and workflow files.
    ref = env.get('GITHUB_REF', '')
    workflow_at = workflow_ref.split('@', 1)[1] if '@' in workflow_ref else ''
    if ref != MAIN_REF or workflow_at != MAIN_REF:
        return (f'{event_name} jobs run here only on {MAIN_REF}, not on ref {ref!r} '
                f'(workflow {workflow_ref!r}); test a branch through its pull request')
    return None


def installed(env, current=__file__):
    """Compare the hook installed on this runner with this file.

    Returns ('ok' | 'unknown' | 'stale', message). It runs as a job step, from
    a checkout, so it is a reminder for the runner's owner and no protection:
    what protects the runner is the installed hook itself."""
    hook = env.get('ACTIONS_RUNNER_HOOK_JOB_STARTED', '')
    if not hook:
        return 'unknown', ('ACTIONS_RUNNER_HOOK_JOB_STARTED is not visible to this job, so the installed KVM runner guard '
                           'cannot be compared with this revision; check on the runner that it is installed (see the header '
                           'of scripts/release/kvm-runner-guard.py)')
    if not hook.endswith('.sh'):
        return 'stale', (f'the runner hook {hook} does not end in .sh, so the runner refuses it. ' + INSTALL)
    wrapper = os.path.join(os.path.dirname(os.path.abspath(current)), 'kvm-runner-guard.sh')
    for path, source in ((hook, wrapper), (hook[:-len('.sh')], current)):
        try:
            with open(path, 'rb') as a, open(source, 'rb') as b:
                same = a.read() == b.read()
        except OSError as e:
            return 'stale', f'cannot read the installed KVM runner guard {path}: {e}. ' + INSTALL
        if not same:
            return 'stale', (f'the KVM runner guard installed at {path} is not scripts/release/{os.path.basename(source)} '
                             'of this revision. ' + INSTALL)
    return 'ok', f'KVM runner guard: {hook} is this revision\'s'


def main():
    if sys.argv[1:] == ['check-installed']:
        state, message = installed(os.environ)
        if state == 'stale':
            print(f'::error::{message}', file=sys.stderr)
            sys.exit(1)
        print(f'::warning::{message}' if state == 'unknown' else message)
        return
    reason = refusal(os.environ)
    if reason:
        print(f'::error::KVM runner guard refused this job: {reason}', file=sys.stderr)
        sys.exit(1)
    print('KVM runner guard: job allowed')


if __name__ == '__main__':
    main()
