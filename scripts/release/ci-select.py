#!/usr/bin/env python3
"""Classify changes; uncertainty always selects validation."""
import os,subprocess

# What only the end-to-end suite (tests/e2e) checks against a real daemon and
# real VMs: the CLI and daemon, and the packages that build, run, connect and
# store. A pull request that changes them runs the KVM jobs before the merge,
# not after it.
E2E_COVERED=('cmd/jerboa/','cmd/jerboad/','internal/apiserver/','internal/builder/','internal/compose/',
             'internal/dnsserver/','internal/network/','internal/vm/','internal/volume/','scripts/run-e2e.sh')

# What decides which jobs reach the self-hosted KVM runner and under which
# review. The runner's hook refuses the KVM jobs of a pull request that changes
# any of it (kvm-runner-guard.py, RUNNER_PATHS), so such a pull request skips
# them here and they run on main after the merge.
RUNNER_PATHS=('.github/workflows/','scripts/release/kvm-runner-guard','scripts/release/whp-runner-guard')

def touches_runner_paths(paths):
    return any(p.startswith(RUNNER_PATHS) for p in paths)

def classify(paths):
    enabled=any(not (p.startswith('docs/') or p.endswith('.md')) for p in paths)
    # VERSION.md is metadata, not permission to publish. A change of the
    # pinned Rust kernel requires the expensive suite even on a PR; every main push validates fully.
    # The installer and what the upgrade test drives decide whether an
    # installed machine survives the next release.
    full=any(p.startswith(('rust-kernel.lock','spark.lock','.github/','scripts/release/','tests/integration/','tests/e2e/','scripts/install.sh')+E2E_COVERED) for p in paths)
    return enabled,full

if __name__=='__main__':
    event=os.environ.get('EVENT','');base=os.environ.get('BASE','');head=os.environ.get('HEAD','HEAD')
    try:
        if not base or set(base)=={'0'}:raise ValueError('Unknown base')
        paths=subprocess.check_output(['git','diff','--name-only',base,head],text=True).splitlines()
        enabled,full=classify(paths)
        kvm=not touches_runner_paths(paths)
        if not paths:enabled,full=True,True
    except (ValueError,subprocess.CalledProcessError):enabled,full,kvm=True,True,True
    if event in ('push','workflow_dispatch'):full,kvm=True,True
    with open(os.environ['GITHUB_OUTPUT'],'a') as out:
        out.write(f'enabled={str(enabled).lower()}\nfull={str(full).lower()}\nkvm={str(kvm).lower()}\n')
