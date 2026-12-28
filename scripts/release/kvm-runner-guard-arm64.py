#!/usr/bin/env python3
"""Job-started hook for the self-hosted Linux ARM64 KVM runner: refuse jobs it must not run.

The machine is a self-hosted ARM64 KVM runner registered for JerboaVM/jerboa
(labels: self-hosted, Linux, ARM64, kvm-arm64). Every job that may run here is one
that runs only on reviewed code on refs/heads/main (push to main, nightly
schedule, or maintainer dispatch of a release candidate / ARM64 E2E run).
Pull requests, from forks or branches of this repository, never run here.

Install (on the runner machine, as root):

  install -o root -g root -m 0755 scripts/release/kvm-runner-guard-arm64.py /usr/local/libexec/jerboa-arm64-kvm-runner-guard
  install -o root -g root -m 0755 scripts/release/kvm-runner-guard-arm64.sh /usr/local/libexec/jerboa-arm64-kvm-runner-guard.sh
  # In the runner's .env file (next to its config), then restart the runner service:
  ACTIONS_RUNNER_HOOK_JOB_STARTED=/usr/local/libexec/jerboa-arm64-kvm-runner-guard.sh

Install from a reviewed revision of main and re-install after changing either
file: the runner never reads them from a checkout. `kvm-runner-guard-arm64.py
check-installed` fails when the installed copy differs from the checkout's.

Optional settings in the same .env file:
  JERBOA_ARM64_KVM_WORKFLOWS  workflow files allowed to run here, as
                              owner/repo/.github/workflows/<file>, space-separated
  JERBOA_ARM64_KVM_EVENTS     triggering events allowed (default below)
"""
import hashlib
import os
import sys
from pathlib import Path

DEFAULT_WORKFLOWS = (
    'JerboaVM/jerboa/.github/workflows/linux-arm64-e2e.yml '
    'JerboaVM/jerboa/.github/workflows/release.yml'
)
DEFAULT_EVENTS = 'push schedule workflow_dispatch'
MAIN_REF = 'refs/heads/main'
INSTALL = (
    'On the ARM64 KVM runner, from a reviewed checkout of main, install both files '
    'as the header of scripts/release/kvm-runner-guard-arm64.py says, restart the '
    'runner service and re-run this job'
)


def setting(env, name, default):
    val = (env.get(name) or '').strip()
    return val if val else default


def check(env):
    """Return None if the job is allowed, or a refusal reason."""
    repo = (env.get('GITHUB_REPOSITORY') or '').strip()
    event = (env.get('GITHUB_EVENT_NAME') or '').strip()
    workflow_ref = (env.get('GITHUB_WORKFLOW_REF') or '').strip()
    ref = (env.get('GITHUB_REF') or '').strip()

    events = setting(env, 'JERBOA_ARM64_KVM_EVENTS', DEFAULT_EVENTS).split()
    if event not in events:
        return f"event '{event}' may not use this runner"

    if '@' in workflow_ref:
        path, workflow_at = workflow_ref.split('@', 1)
    else:
        path, workflow_at = workflow_ref, ''

    allowed = setting(env, 'JERBOA_ARM64_KVM_WORKFLOWS', DEFAULT_WORKFLOWS).split()
    if not repo or not path.startswith(f'{repo}/.github/workflows/') or path not in allowed:
        return f"workflow '{workflow_ref}' of repository '{repo}' may not use this runner"

    if ref != MAIN_REF or workflow_at != MAIN_REF:
        return f"jobs run here only on {MAIN_REF}, not on ref '{ref}' (workflow '{workflow_ref}')"

    return None


def sha256(path):
    return hashlib.sha256(Path(path).read_bytes()).hexdigest()


def check_installed(env=None, repo_dir=None):
    """Verify the installed hook and .sh launcher match this checkout."""
    env = os.environ if env is None else env
    hook = (env.get('ACTIONS_RUNNER_HOOK_JOB_STARTED') or '').strip()
    if not hook:
        print(
            '::warning::ACTIONS_RUNNER_HOOK_JOB_STARTED is not visible to this job; '
            'check on the runner that scripts/release/kvm-runner-guard-arm64.py is installed',
            file=sys.stderr,
        )
        return 0
    here = Path(repo_dir) if repo_dir else Path(__file__).resolve().parent
    hook_path = Path(hook)
    if not hook_path.name.endswith('.sh'):
        print(f'::error::unexpected ARM64 KVM runner hook {hook}; {INSTALL}', file=sys.stderr)
        return 1
    py_installed = hook_path.with_suffix('')
    pairs = [
        (hook_path, here / 'kvm-runner-guard-arm64.sh'),
        (py_installed, here / 'kvm-runner-guard-arm64.py'),
    ]
    for installed, current in pairs:
        if not installed.is_file():
            print(f'::error::installed ARM64 KVM runner guard {installed} is missing; {INSTALL}', file=sys.stderr)
            return 1
        if sha256(installed) != sha256(current):
            print(
                f'::error::installed ARM64 KVM runner guard {installed} differs from '
                f'{current.name} of this revision; {INSTALL}',
                file=sys.stderr,
            )
            return 1
    print('ARM64 KVM runner guard: installed copy matches this revision')
    return 0


def main(argv=None):
    argv = sys.argv[1:] if argv is None else argv
    if argv == ['check-installed']:
        return check_installed()
    reason = check(os.environ)
    if reason:
        print(f'::error::ARM64 KVM runner guard refused this job: {reason}', file=sys.stderr)
        return 1
    print('ARM64 KVM runner guard: job allowed')
    return 0


if __name__ == '__main__':
    sys.exit(main())
