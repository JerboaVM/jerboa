<#
Job-started hook for the self-hosted WHP runner: refuse jobs it must not run.

The machine is an organisation runner shared by Jerboa's Windows E2E workflow
and Spark's hardware workflow. The triggers and `environment: whp` that keep
other code off it are lines of workflow files, and a pushed branch supplies
its own: it can add a workflow naming the runner's labels with neither. This
hook runs on the runner before any step of a job, from a copy the runner
owner installed, so a branch cannot change it. A non-zero exit fails the job
before its steps run.

Every job that may run here is one that waits for no pull request review
(push to main, the nightly schedule, a dispatch), so the hook lets a job run
only when its workflow file is one of the listed ones and both the ref and
the workflow file are refs/heads/main, whose changes were reviewed. Pull
requests, of this repository or of a fork, never run here.

Install (on the runner machine, as an administrator):

  New-Item -ItemType Directory -Force C:\actions-hooks
  Copy-Item scripts\release\whp-runner-guard.ps1 C:\actions-hooks\jerboa-whp-runner-guard.ps1
  # Only administrators may change it:
  icacls C:\actions-hooks /inheritance:r /grant:r 'Administrators:(OI)(CI)F' 'SYSTEM:(OI)(CI)F' 'Users:(OI)(CI)RX'
  # In the runner's .env file (next to its config), then restart the runner service:
  ACTIONS_RUNNER_HOOK_JOB_STARTED=C:\actions-hooks\jerboa-whp-runner-guard.ps1

Install from a reviewed revision of main and re-install after changing this
file: the runner never reads it from a checkout. The Windows E2E workflow
fails when the installed copy differs from its checkout's.

Optional settings in the same .env file:
  JERBOA_WHP_WORKFLOWS  workflow files allowed to run here, as
                        owner/repo/.github/workflows/<file>, space-separated (default below)
  JERBOA_WHP_EVENTS     triggering events allowed (default below)
#>
$ErrorActionPreference = 'Stop'

$DefaultWorkflows = 'JerboaVM/jerboa/.github/workflows/windows-e2e.yml JerboaVM/jerboa/.github/workflows/release.yml JerboaVM/Spark/.github/workflows/hardware.yml'
$DefaultEvents = 'push schedule workflow_dispatch'
$MainRef = 'refs/heads/main'

function Get-Setting([string]$Name, [string]$Default) {
    $value = [Environment]::GetEnvironmentVariable($Name)
    if ([string]::IsNullOrWhiteSpace($value)) { return $Default }
    return $value
}

function Get-Refusal {
    $repo = [string]$env:GITHUB_REPOSITORY
    $eventName = [string]$env:GITHUB_EVENT_NAME
    $workflowRef = [string]$env:GITHUB_WORKFLOW_REF
    $ref = [string]$env:GITHUB_REF

    $events = (Get-Setting 'JERBOA_WHP_EVENTS' $DefaultEvents) -split '\s+' | Where-Object { $_ }
    if ($events -notcontains $eventName) {
        return "event '$eventName' may not use this runner"
    }
    # owner/repo/.github/workflows/<file>@<ref>: the top-level workflow.
    $at = $workflowRef.IndexOf('@')
    if ($at -lt 0) {
        $path = $workflowRef
        $workflowAt = ''
    } else {
        $path = $workflowRef.Substring(0, $at)
        $workflowAt = $workflowRef.Substring($at + 1)
    }
    $allowed = (Get-Setting 'JERBOA_WHP_WORKFLOWS' $DefaultWorkflows) -split '\s+' | Where-Object { $_ }
    # Exact, case-sensitive matches: -ccontains, and the repository must be
    # the one the workflow file belongs to.
    if (-not $repo -or -not $path.StartsWith("$repo/.github/workflows/", [StringComparison]::Ordinal) -or $allowed -cnotcontains $path) {
        return "workflow '$workflowRef' of repository '$repo' may not use this runner"
    }
    if ($ref -cne $MainRef -or $workflowAt -cne $MainRef) {
        return "jobs run here only on $MainRef, not on ref '$ref' (workflow '$workflowRef')"
    }
    return $null
}

$reason = Get-Refusal
if ($reason) {
    [Console]::Error.WriteLine("::error::WHP runner guard refused this job: $reason")
    exit 1
}
Write-Output 'WHP runner guard: job allowed'
exit 0
