import { spawnSync } from "node:child_process";
import { createHash } from "node:crypto";
import {
  chmodSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  statSync,
  writeFileSync,
} from "node:fs";
import { homedir, tmpdir } from "node:os";
import path from "node:path";

/**
 * The Windows installer contract: the Worker role `/install.ps1` serves, and the Node role it
 * refuses since Hub mode retired.
 *
 * Two halves, and the difference between them is the honest part of this file:
 *
 * 1. Assertions on the rendered text. These always run, and they pin the properties that are
 *    statements about the script itself — the pin is the trust root, `install-meta` is KEY=value,
 *    no frozen identifier moved, no native call skips its `$LASTEXITCODE`.
 * 2. Assertions that RUN the rendered script under `pwsh`, in a sandbox whose `USERPROFILE`, `PATH`
 *    and every Windows-only cmdlet are stubs — the same shape `installScript.test.ts` uses to run
 *    the bash installer without touching the machine running the suite.
 *
 * What the second half does NOT prove: this is PowerShell 7 on the suite's own OS, not Windows
 * PowerShell 5.1 on Windows, and every Windows-only cmdlet it reaches is a stub whose ARGUMENTS are
 * asserted and whose behaviour is not. `PSUseCompatibleSyntax` and `PSUseCompatibleCommands`
 * against a 5.1 profile cover what a parse on 7 cannot. An end-to-end Windows install remains
 * unexecuted; nothing in this file should be read as claiming otherwise.
 *
 * @vitest-environment node
 */
import { afterAll, describe, expect, it } from "vitest";

import { AGENT_RELEASE, type AgentRelease } from "../convex/agentRelease.ts";
import { renderInstallScript } from "../convex/installScript.ts";
import { renderWindowsInstallScript } from "../convex/installScriptPowerShell.ts";
import { WINDOWS_UPDATE_HEALTH_CHECK } from "../convex/installScriptPowerShellUpdate.ts";
import { resolveSiteUrl } from "../convex/siteUrl.ts";
import { UPDATE_READINESS_JS, UPDATE_READY_TIMEOUT_SECONDS } from "../convex/updateHealthCheck.ts";

const SITE_URL = "https://example.convex.site";
const TEST_REPO = "runner-center-tests/runner-center";
const MACHINE_TOKEN = "a".repeat(32);

const CURRENT: AgentRelease = {
  repo: TEST_REPO,
  version: "1.4.2",
  sha256: "",
  infraAgent: {},
  mesh: {},
  cacheService: {},
  controller: {},
};
const OLDER: AgentRelease = { ...CURRENT, version: "1.3.0" };

const sandboxes: string[] = [];
afterAll(() => {
  for (const directory of sandboxes) {
    rmSync(directory, { recursive: true, force: true });
  }
});

const PWSH = resolvePwsh();

/**
 * PowerShell is not a build dependency of this repository, so the executed half degrades to a skip
 * rather than a failure on a machine without it. CI does not get that option: `.github/workflows/
 * ci.yml` renders and parses the script in its own step, so an absent `pwsh` there is a red build
 * rather than a quietly missing check.
 */
function resolvePwsh() {
  const located = spawnSync("sh", ["-c", "command -v pwsh"], { encoding: "utf8" });
  const executable = located.status === 0 ? located.stdout.trim() : "";
  if (!executable) return undefined;
  // An absolute path, because the sandbox below replaces PATH wholesale and execvpe would then
  // look for pwsh somewhere it deliberately is not.
  const probe = spawnSync(
    executable,
    ["-NoProfile", "-Command", "$PSVersionTable.PSVersion.Major"],
    {
      encoding: "utf8",
    },
  );
  return probe.status === 0 ? executable : undefined;
}

function writeExecutable(filePath: string, contents: string) {
  writeFileSync(filePath, contents);
  chmodSync(filePath, 0o755);
}

// ---------------------------------------------------------------------------------------------
// The rendered script
// ---------------------------------------------------------------------------------------------

describe("the rendered Windows installer", () => {
  const script = renderWindowsInstallScript(SITE_URL, AGENT_RELEASE);

  it("serves the Worker role, with one dispatch", () => {
    expect(script).toMatch(/if \(\$Role -eq "worker"\) \{\n {2}Install-Worker/);
    expect(script).toMatch(/Fail "Unknown -Role: \$Role \(expected worker\)"/);
  });

  // The Windows Node role ran only in Hub mode. -Role keeps its old default, so a Node command
  // already in the wild, which never passed -Role, fails with the reason instead of installing a
  // Worker.
  it("keeps -Role defaulting to node, and refuses the Node role with the reason", () => {
    const params = script.slice(
      script.indexOf("param("),
      script.indexOf(")\n$ErrorActionPreference"),
    );
    expect(params).toMatch(/\[string\]\$Role = "node"/);
    expect(params).not.toMatch(/\$Hub|\$Source|\$Install/);
    expect(script).toMatch(
      /if \(\$Role -eq "node"\) \{\n {2}Fail "The Windows Node role ran only in Hub mode, which retired on 2026-11-08\./,
    );
    expect(script).toMatch(/release v0\.2\.0-rc\.19 still has the Windows Node role/);
    expect(script).not.toMatch(/"connect", "--hub"|-TaskName "PortlessAgent"|Get-RenamedEnv/);
  });

  it("refuses the retired Node flags on a Worker", () => {
    expect(script).toMatch(/foreach \(\$nodeOnly in @\('-Hub', '-Source', '-Install'\)\)/);
    // Captured at script scope: $args inside Install-Worker holds the function's own (empty)
    // arguments, so reading it there would accept every retired flag in silence.
    expect(script).toMatch(/\$unboundArguments = @\(\$args\)/);
    expect(script).not.toMatch(/function Install-Worker[\s\S]*\$args\b/);
  });

  it("carries the release this deployment pins, as the Worker's trust root", () => {
    expect(script).toMatch(new RegExp(`\\$pinnedVersion = '${AGENT_RELEASE.version}'`));
    expect(script).toMatch(new RegExp(`\\$pinnedSha256 = '${AGENT_RELEASE.sha256}'`));
    expect(script).toMatch(
      new RegExp(`\\$agentRepo = '${AGENT_RELEASE.repo.replace("/", "\\/")}'`),
    );
    expect(script).toMatch(
      /Agent archive does not match the checksum pinned by this EraInfra deployment/,
    );
    expect(script.includes("__")).toBe(false);
  });

  it("never downloads a mutable ref and never builds on the target", () => {
    expect(script).not.toMatch(/archive\/refs\/heads/);
    expect(script).toMatch(/releases\/download\/v\$installVersion/);
    // npm ci installs exactly the tree the shipped lockfile names. Nothing here resolves a version
    // range, and nothing compiles: the archive is prebuilt.
    expect(script).toMatch(/-CommandArgs @\('ci', '--omit=dev', '--no-audit', '--no-fund'\)/);
    const npmInvocations = [...script.matchAll(/\$npmCmd -CommandArgs @\(([^)]*)\)/g)].map(
      (match) => match[1],
    );
    expect(npmInvocations).toHaveLength(1);
    for (const invocation of npmInvocations) {
      expect(invocation).not.toMatch(/'install'/);
      expect(invocation).not.toMatch(/'run'/);
    }
  });

  // KEY=value, the same five keys in the same order the POSIX installer writes, because
  // start-agent.ps1 and rc.ps1 read it with a prefix match rather than a parser.
  it("writes install-meta as KEY=value, not JSON", () => {
    expect(script).toMatch(/"SITE_URL=\$siteUrl",/);
    expect(script).toMatch(/"NODE_BIN=\$nodeBin",/);
    expect(script).toMatch(/"MACHINE_NAME=\$machineName",/);
    expect(script).toMatch(/"SERVICE_KIND=\$serviceKind",/);
    expect(script).toMatch(/"AGENT_VERSION=\$agentVersion"/);
    expect(script).not.toMatch(/ConvertTo-Json[^\n]*\$metaFile/);
  });

  it("keeps every frozen identifier the release publishes", () => {
    expect(script).toMatch(/erainfra-agent-\$installVersion\.tar\.gz/);
    expect(script).toMatch(/runner-center-agent-\$installVersion\.tar\.gz/);
    expect(script).toMatch(/--strip-components=1/);
    expect(script).toMatch(/agent\.previous/);
  });

  // #48's finding, applied: $ErrorActionPreference says nothing about a native exit code, so every
  // native call has to be routed through the one helper that checks $LASTEXITCODE. This asserts
  // there is no second, unchecked way to call one.
  it("routes every native invocation through the exit-code check", () => {
    expect(script).toMatch(/if \(\$LASTEXITCODE -ne 0\) \{ Fail/);
    const workerBody = script.slice(
      script.indexOf("function Install-Worker {"),
      script.indexOf("# The dispatch, and the only place either role is chosen"),
    );
    for (const [what, call] of [
      ["unpacking the archive", /Invoke-Native -Exe 'tar\.exe'/],
      ["locking a path down", /Invoke-Native -Exe 'icacls\.exe'/],
      ["installing dependencies", /Invoke-Native -Exe \$npmCmd/],
    ] as const) {
      expect(script, what).toMatch(call);
    }

    // Every remaining `& $x` in the Worker half, each one exempt for a stated reason. A new one
    // shows up here and has to earn its place rather than slipping in unchecked.
    const bareCalls = [...new Set([...workerBody.matchAll(/& \$(\w+)/g)].map((m) => m[1]))];
    expect(bareCalls.toSorted()).toEqual([
      "bundledNode", // node -p, probing a runtime's major version: the value returned IS the check
      "candidate", //   the same probe, for a Node already on PATH
      "installer", //   rc.ps1's update: a scriptblock, not a native program
      "nodeBin", //     start-agent.ps1 launching the agent, which then exits $LASTEXITCODE itself
      "nodeExe", //     node --version, for the line reporting which runtime was found
    ]);
  });

  it("hashes every download through one helper", () => {
    expect(script.match(/Get-FileHash/g)).toHaveLength(1);
    expect(script).toMatch(/function Get-Sha256\(\$path\) \{\n {2}return \(Get-FileHash/);
  });

  // The persistence mechanism was decided by user-scope DPAPI: build-image.ps1 wrote the guest
  // credential with Export-Clixml, so the agent had to run as the account that built the image.
  // #89 moved the credential to machine scope, which lifts that constraint; what still ties the
  // task to the installing account is RC_HOME under its %USERPROFILE%. A boot-time service is its
  // own change, so the mechanism stays and the script states the current reason and the cost.
  it("runs the agent as the installing account, from a logon task, and says why", () => {
    expect(script).toMatch(/New-ScheduledTaskPrincipal -UserId \$taskUser -LogonType Interactive/);
    expect(script).toMatch(/if \(-not \$env:USERNAME\) \{/);
    expect(script).not.toMatch(/LogonType S4U/);
    expect(script).not.toMatch(/NT AUTHORITY/);
    // No Windows service, and therefore no third-party service wrapper in the supply chain.
    expect(script).not.toMatch(/winsw/i);
    expect(script).not.toMatch(/New-Service|sc\.exe/);
    // The reason is in the script, not only in the PR that wrote it, and it is the current one.
    expect(script).toMatch(/machine-scope DPAPI/);
    expect(script).toMatch(/RC_HOME under its %USERPROFILE%/);
    // And the cost is stated rather than hidden.
    expect(script).toMatch(/starts at LOGON/);
  });

  it("bakes in the given origin, and refuses one it could not quote safely", () => {
    const site = resolveSiteUrl("https://example.convex.site/nested/?a=1#b");
    expect(site.ok).toBe(true);
    const rendered = renderWindowsInstallScript(site.ok ? site.siteUrl : "", AGENT_RELEASE);
    expect([...rendered.matchAll(/^ {2}\$siteUrl = '([^']*)'$/gm)].map((m) => m[1])).toEqual([
      "https://example.convex.site",
    ]);
    expect(() =>
      renderWindowsInstallScript("https://evil.example/';rm -rf /;'", AGENT_RELEASE),
    ).toThrow(/cannot be rendered/);
  });

  it("says what readiness has to prove before a Windows Worker is scheduled onto", () => {
    expect(script).toMatch(/scheduled onto once readiness proves the Hyper-V module/);
    expect(script).not.toMatch(/preview-gated/);
  });

  // updateHealthCheck.ts owns the update health check's deadline and its reader of the readiness
  // answer. Both installers embed them, so a change there reaches Windows and POSIX Workers alike.
  it("embeds the update health check both installers share", () => {
    const bash = renderInstallScript(SITE_URL, AGENT_RELEASE);
    expect(script).toContain(`$readyTimeoutSeconds = ${UPDATE_READY_TIMEOUT_SECONDS}\n`);
    expect(bash).toContain(`READY_TIMEOUT=${UPDATE_READY_TIMEOUT_SECONDS}\n`);
    expect(script).toContain(`$readinessReader = @'\n${UPDATE_READINESS_JS}\n'@`);
    // Embedded once and verbatim: a replacement string would read the fragment's "$'" as a pattern.
    expect(script).toContain(`\n${WINDOWS_UPDATE_HEALTH_CHECK}\n`);
    expect(script.match(/function Undo-Update/g)).toHaveLength(1);
    expect(bash).toContain(`READINESS_JS='\n${UPDATE_READINESS_JS}\n'`);
    // Both quote the program literally, and this script must stay pure ASCII.
    expect(UPDATE_READINESS_JS).not.toContain("'");
    expect(UPDATE_READINESS_JS).toMatch(/^[\x20-\x7e\n]*$/);
    expect(script).toMatch(/^[\t\n\r\x20-\x7e]*$/);
  });

  // bash keeps the machine token in a 0600 header file. Here it lives only in a hashtable handed
  // to Invoke-WebRequest, so no file, log line or child process's argv carries it.
  it("sends the machine token only in an in-process request header", () => {
    expect(script).toMatch(
      /\$readinessHeaders\['Authorization'\] = 'Bearer ' \+ \$tokenLine\.Substring/,
    );
    expect(script).toMatch(
      /Invoke-WebRequest -Uri "\$siteUrl\/agents\/readiness" -Headers \$readinessHeaders/,
    );
    expect(script.match(/\$readinessHeaders/g)).toHaveLength(3);
    expect(script.match(/\$tokenLine/g)).toHaveLength(3);
    expect(script).toMatch(/\$readinessReader \| & \$nodeExe - @readerArgs/);
  });
});

// ---------------------------------------------------------------------------------------------
// The executed script
// ---------------------------------------------------------------------------------------------

/**
 * Every Windows-only surface the Worker path touches, replaced by something the suite can watch.
 *
 * Defined in the runner's scope rather than patched into the script: PowerShell resolves a function
 * before a cmdlet and walks the scope chain outward, so the installer runs unmodified and still
 * reaches these. `Register-ScheduledTask` and friends record their arguments so the tests can
 * assert on what the installer asked for, which is as far as an off-Windows suite can go.
 */
// No param() block: every argument lands in $args verbatim, and @args splatting is the one
// pass-through form that still binds -Role and -Token as named parameters rather than positionally.
const RUNNER = String.raw`$ErrorActionPreference = 'Stop'

function Read-Route($uri) {
  foreach ($line in (Get-Content -LiteralPath $env:RC_TEST_ROUTES)) {
    $parts = $line -split '\|'
    if ($parts[0] -eq $uri) { return $parts }
  }
  return $null
}

function Invoke-WebRequest {
  [CmdletBinding()]
  param(
    [string]$Uri,
    [string]$OutFile,
    [switch]$UseBasicParsing,
    [switch]$PassThru,
    [string]$Method,
    [string]$ContentType,
    [hashtable]$Headers,
    [int]$TimeoutSec,
    $Body
  )
  Add-Content -LiteralPath $env:RC_TEST_REQUEST_LOG -Value $Uri
  if ($Body) { Add-Content -LiteralPath $env:RC_TEST_REQUEST_LOG -Value ('BODY ' + $Body) }
  if ($Headers -and $Headers['Authorization']) {
    Add-Content -LiteralPath $env:RC_TEST_REQUEST_LOG -Value ('AUTHORIZATION ' + $Headers['Authorization'])
  }
  $route = Read-Route $Uri
  if (-not $route) { throw "no route for $Uri" }
  $status = [int]$route[1]
  if ($status -ge 400) { throw "HTTP $status for $Uri" }
  if ($OutFile) {
    Copy-Item -LiteralPath $route[2] -Destination $OutFile -Force
    if ($PassThru) { return [pscustomobject]@{ StatusCode = $status } }
    return
  }
  return [pscustomobject]@{ StatusCode = $status; Content = (Get-Content -Raw -LiteralPath $route[2]) }
}

function Get-CimInstance {
  [CmdletBinding()]
  param([string]$ClassName)
  return [pscustomobject]@{
    NumberOfLogicalProcessors = 8
    TotalPhysicalMemory       = [int64]17179869184
    HypervisorPresent         = $true
  }
}

function New-ScheduledTaskAction {
  [CmdletBinding()] param([string]$Execute, [string]$Argument)
  return [pscustomobject]@{ Execute = $Execute; Argument = $Argument }
}
function New-ScheduledTaskTrigger {
  [CmdletBinding()] param([switch]$AtLogOn, [switch]$AtStartup)
  return [pscustomobject]@{ AtLogOn = [bool]$AtLogOn }
}
function New-ScheduledTaskSettingsSet {
  [CmdletBinding()]
  param(
    [switch]$AllowStartIfOnBatteries,
    [switch]$DontStopIfGoingOnBatteries,
    $ExecutionTimeLimit,
    $RestartCount,
    $RestartInterval
  )
  return [pscustomobject]@{ RestartCount = $RestartCount }
}
function New-ScheduledTaskPrincipal {
  [CmdletBinding()] param([string]$UserId, [string]$LogonType, [string]$RunLevel)
  return [pscustomobject]@{ UserId = $UserId; LogonType = $LogonType }
}
function Register-ScheduledTask {
  [CmdletBinding()] param([string]$TaskName, $Action, $Trigger, $Principal, $Settings, [switch]$Force)
  Add-Content -LiteralPath $env:RC_TEST_SERVICE_LOG -Value "register $TaskName $($Action.Argument)"
  Add-Content -LiteralPath $env:RC_TEST_SERVICE_LOG -Value "principal $($Principal.UserId) $($Principal.LogonType)"
  return [pscustomobject]@{ TaskName = $TaskName }
}
function Unregister-ScheduledTask {
  [CmdletBinding()] param([string]$TaskName, [switch]$Confirm)
  Add-Content -LiteralPath $env:RC_TEST_SERVICE_LOG -Value "unregister $TaskName"
}
function Get-ScheduledTask {
  [CmdletBinding()] param([string]$TaskName)
  return [pscustomobject]@{ TaskName = $TaskName; State = 'Running' }
}
function Stop-ScheduledTask {
  [CmdletBinding()] param([string]$TaskName)
  Add-Content -LiteralPath $env:RC_TEST_SERVICE_LOG -Value "stop $TaskName"
}
# Starting the task runs the launcher the installer just generated, which is the only way to find
# out whether it reads install-meta, resolves NODE_BIN and appends to agent.log. Publishing the
# versioned readiness signal is the agent's job, and the stub node.exe does not do it, so this
# stands in for it. RC_TEST_CONNECT=0 is a machine where the agent starts and never connects.
# A started version with a file in RC_TEST_READINESS_DIR then becomes what GET /agents/readiness
# answers, which is how a test plays the control plane seeing the new, or the restored, Agent report.
function Start-ScheduledTask {
  [CmdletBinding()] param([string]$TaskName)
  Add-Content -LiteralPath $env:RC_TEST_SERVICE_LOG -Value "start $TaskName"
  $rcHome = Join-Path $env:USERPROFILE '.runner-center'
  $launcher = Join-Path $rcHome 'start-agent.ps1'
  if (Test-Path -LiteralPath $launcher) {
    $here = Get-Location
    try { & $launcher } catch { Add-Content -LiteralPath $env:RC_TEST_SERVICE_LOG -Value "launcher failed: $_" }
    Set-Location $here
  }
  if ($env:RC_TEST_CONNECT -ne '1') { return }
  $manifest = Join-Path (Join-Path $rcHome 'agent') 'package.json'
  if (-not (Test-Path -LiteralPath $manifest)) { return }
  $version = (Get-Content -Raw -LiteralPath $manifest | ConvertFrom-Json).version
  Set-Content -LiteralPath (Join-Path $rcHome 'agent.ready') -Value $version
  $reported = Join-Path $env:RC_TEST_READINESS_DIR "$version.json"
  if (Test-Path -LiteralPath $reported) {
    Copy-Item -LiteralPath $reported -Destination (Join-Path $env:RC_TEST_READINESS_DIR 'current.json') -Force
  }
}


& $env:RC_TEST_SCRIPT @args
exit $LASTEXITCODE
`;

/**
 * A Node.js that answers the version question the installer asks it, and an npm that records its
 * argv. The update health check's readiness reader (`node - MODE FILE ...`, the program on stdin)
 * runs on the suite's own Node.js, because what it prints is what the installer acts on.
 */
const NODE_STUB = `#!/usr/bin/env bash
if [ "$1" = "-" ]; then exec "$RC_TEST_REAL_NODE" "$@"; fi
# Windows PowerShell 5.1 strips double quotes from a native argument; pwsh, which runs here, keeps
# them, so a program that carries one is answered the way a broken program would be.
if [ "$1" = "-p" ]; then
  case "$2" in *'"'*) exit 1 ;; esac
  exec "$RC_TEST_REAL_NODE" -p "((process) => ($2))({ version: 'v22.0.0', versions: { node: '22.0.0' } })"
fi
if [ "$1" = "--version" ]; then printf 'v22.0.0\\n'; exit 0; fi
printf 'agent stub running %s\\n' "$1"
exit 0
`;

const NPM_STUB = `#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$RC_TEST_NPM_LOG"
if [ "$RC_TEST_NPM_FAIL" = "1" ]; then printf 'npm stub failure\\n' >&2; exit 1; fi
if [ "$1" = "ci" ]; then mkdir -p node_modules && printf 'installed\\n' > node_modules/.installed; fi
exit 0
`;

/** bsdtar under the name the installer looks for; icacls with nothing to enforce off NTFS. */
const TAR_STUB = `#!/usr/bin/env bash
exec /usr/bin/tar "$@"
`;
const ICACLS_STUB = `#!/usr/bin/env bash
printf '%s\\n' "$*" >> "$RC_TEST_ICACLS_LOG"
exit 0
`;
const OPEN_STUB = `#!/usr/bin/env bash
printf 'unexpected open invocation: %s\\n' "$*" >&2
exit 126
`;

type WinSandbox = {
  root: string;
  home: string;
  rcHome: string;
  scriptPath: string;
  runnerPath: string;
  routesPath: string;
  binDir: string;
  fixtures: string;
  requestLog: string;
  npmLog: string;
  serviceLog: string;
  icaclsLog: string;
  readinessDir: string;
};

function createWinSandbox(release: AgentRelease, options: { withNode?: boolean } = {}): WinSandbox {
  const root = mkdtempSync(path.join(tmpdir(), "erainfra-win-install-"));
  sandboxes.push(root);
  const home = path.join(root, "home");
  const binDir = path.join(root, "bin");
  const fixtures = path.join(root, "fixtures");
  const readinessDir = path.join(root, "readiness");
  for (const directory of [home, binDir, fixtures, readinessDir]) {
    mkdirSync(directory, { recursive: true });
  }
  expect(home, "the sandbox must not be the real home directory").not.toBe(homedir());

  if (options.withNode !== false) {
    writeExecutable(path.join(binDir, "node.exe"), NODE_STUB);
    writeExecutable(path.join(binDir, "npm.cmd"), NPM_STUB);
  }
  writeExecutable(path.join(binDir, "tar.exe"), TAR_STUB);
  writeExecutable(path.join(binDir, "icacls.exe"), ICACLS_STUB);
  if (process.platform !== "win32") {
    writeExecutable(path.join(binDir, "open"), OPEN_STUB);
  }

  const scriptPath = path.join(root, "install.ps1");
  writeFileSync(scriptPath, renderWindowsInstallScript(SITE_URL, release));
  const runnerPath = path.join(root, "runner.ps1");
  writeFileSync(runnerPath, RUNNER);
  const routesPath = path.join(root, "routes");
  writeFileSync(routesPath, "");

  return {
    root,
    home,
    rcHome: path.join(home, ".runner-center"),
    scriptPath,
    runnerPath,
    routesPath,
    binDir,
    fixtures,
    requestLog: path.join(root, "requests.log"),
    npmLog: path.join(root, "npm.log"),
    serviceLog: path.join(root, "service.log"),
    icaclsLog: path.join(root, "icacls.log"),
    readinessDir,
  };
}

function repin(sandbox: WinSandbox, release: AgentRelease) {
  writeFileSync(sandbox.scriptPath, renderWindowsInstallScript(SITE_URL, release));
}

function route(sandbox: WinSandbox, url: string, filePath: string, status = 200) {
  const existing = readFileSync(sandbox.routesPath, "utf8");
  writeFileSync(sandbox.routesPath, `${existing}${url}|${status}|${filePath}\n`);
}

/** A release archive shaped the way the packager produces one, plus its published checksum. */
function publishRelease(
  sandbox: WinSandbox,
  release: AgentRelease,
  marker: string,
  options: { digestOverride?: string } = {},
) {
  const stage = path.join(sandbox.fixtures, `stage-${release.version}`, "agent");
  mkdirSync(path.join(stage, "dist"), { recursive: true });
  mkdirSync(path.join(stage, "provisioners"), { recursive: true });
  writeFileSync(path.join(stage, "dist", "index.js"), `// ${marker}\n`);
  writeFileSync(path.join(stage, "package.json"), `{"version":"${release.version}"}\n`);
  writeFileSync(path.join(stage, "package-lock.json"), '{"lockfileVersion":3}\n');
  writeFileSync(path.join(stage, "provisioners", "provision-win.ps1"), "# provisioner\n");

  const assetName = `erainfra-agent-${release.version}.tar.gz`;
  const archivePath = path.join(sandbox.fixtures, assetName);
  const tar = spawnSync("tar", ["-czf", archivePath, "-C", path.dirname(stage), "agent"]);
  expect(tar.status, tar.stderr?.toString()).toBe(0);

  const sha256 = createHash("sha256").update(readFileSync(archivePath)).digest("hex");
  const checksumPath = `${archivePath}.sha256`;
  writeFileSync(checksumPath, `${options.digestOverride ?? sha256}  ${assetName}\n`);

  const base = `https://github.com/${release.repo}/releases/download/v${release.version}`;
  route(sandbox, `${base}/${assetName}`, archivePath);
  route(sandbox, `${base}/${assetName}.sha256`, checksumPath);
  return { sha256, archivePath };
}

function publishRegistration(sandbox: WinSandbox) {
  const responsePath = path.join(sandbox.fixtures, "register.json");
  writeFileSync(
    responsePath,
    JSON.stringify({ machineToken: MACHINE_TOKEN, convexUrl: "https://example.convex.cloud" }),
  );
  route(sandbox, `${SITE_URL}/agents/register`, responsePath);
}

/** One Profile row of GET /agents/readiness (workerApi.readiness). */
type ProfileReadiness = {
  profile: string;
  state: "preparing" | "ready" | "degraded" | "failed" | "unreported";
  checkedAt?: number;
  failedChecks?: string[];
  detail?: string;
};

/** The control plane's clock in the readiness answer the installer reads before the update. */
const CONTROL_PLANE_NOW = 1_800_000_000_000;
/** When the agent the update started reports, an hour after CONTROL_PLANE_NOW. */
const REPORTED_AFTER_RESTART = CONTROL_PLANE_NOW + 3_600_000;
/** When the agent a rollback restored reports, an hour after that. */
const REPORTED_AFTER_ROLLBACK = REPORTED_AFTER_RESTART + 3_600_000;

/**
 * What GET /agents/readiness answers once the agent of `version` has started. The control plane's
 * clock reads the time of the latest report in it.
 */
function readinessAfterStart(sandbox: WinSandbox, version: string, profiles: ProfileReadiness[]) {
  const now = Math.max(CONTROL_PLANE_NOW, ...profiles.map((row) => row.checkedAt ?? 0));
  writeFileSync(
    path.join(sandbox.readinessDir, `${version}.json`),
    JSON.stringify({ now, profiles }),
  );
}

/**
 * Pretend an older agent is already installed and running on this machine. `readiness` is what
 * the control plane answers for it before the update; null serves no readiness route at all.
 */
function seedExistingInstall(
  sandbox: WinSandbox,
  version: string,
  marker: string,
  readiness: ProfileReadiness[] | null = [],
) {
  if (readiness !== null) {
    const current = path.join(sandbox.readinessDir, "current.json");
    writeFileSync(current, JSON.stringify({ now: CONTROL_PLANE_NOW, profiles: readiness }));
    route(sandbox, `${SITE_URL}/agents/readiness`, current);
  }
  const agentDir = path.join(sandbox.rcHome, "agent");
  mkdirSync(path.join(agentDir, "dist"), { recursive: true });
  writeFileSync(path.join(agentDir, "dist", "index.js"), `// ${marker}\n`);
  writeFileSync(path.join(agentDir, "package.json"), `{"version":"${version}"}\n`);
  writeFileSync(
    path.join(agentDir, ".env"),
    `CONVEX_URL=https://example.convex.cloud\nMACHINE_TOKEN=${MACHINE_TOKEN}\n`,
  );
  writeFileSync(
    path.join(sandbox.rcHome, "install-meta"),
    [
      `SITE_URL=${SITE_URL}`,
      "NODE_BIN=C:\\does\\not\\matter\\node.exe",
      "MACHINE_NAME=seeded-machine",
      "SERVICE_KIND=schtask",
      `AGENT_VERSION=${version}`,
      "",
    ].join("\n"),
  );
  writeFileSync(path.join(sandbox.rcHome, "agent.log"), "");
}

function run(
  sandbox: WinSandbox,
  args: readonly string[],
  options: { connect?: boolean; npmFails?: boolean; script?: string; arch?: string } = {},
) {
  return spawnSync(PWSH ?? "pwsh", ["-NoProfile", "-File", sandbox.runnerPath, ...args], {
    encoding: "utf8",
    env: {
      PATH: `${sandbox.binDir}:/usr/bin:/bin:/usr/sbin:/sbin`,
      HOME: sandbox.home,
      USERPROFILE: sandbox.home,
      COMPUTERNAME: "WIN-TEST-01",
      USERNAME: "rcbuilder",
      USERDOMAIN: "WIN-TEST-01",
      PROCESSOR_ARCHITECTURE: options.arch ?? "AMD64",
      RC_TEST_SCRIPT: options.script ?? sandbox.scriptPath,
      RC_TEST_ROUTES: sandbox.routesPath,
      RC_TEST_REQUEST_LOG: sandbox.requestLog,
      RC_TEST_NPM_LOG: sandbox.npmLog,
      RC_TEST_SERVICE_LOG: sandbox.serviceLog,
      RC_TEST_ICACLS_LOG: sandbox.icaclsLog,
      RC_TEST_NPM_FAIL: options.npmFails === true ? "1" : "0",
      RC_TEST_CONNECT: options.connect === false ? "0" : "1",
      RC_TEST_READINESS_DIR: sandbox.readinessDir,
      RC_TEST_REAL_NODE: process.execPath,
    },
  });
}

function readLog(filePath: string) {
  return existsSync(filePath) ? readFileSync(filePath, "utf8") : "";
}

function agentMarker(sandbox: WinSandbox, directory = "agent") {
  return readFileSync(path.join(sandbox.rcHome, directory, "dist", "index.js"), "utf8").trim();
}

function metaField(sandbox: WinSandbox, key: string) {
  return readFileSync(path.join(sandbox.rcHome, "install-meta"), "utf8")
    .split("\n")
    .find((line) => line.startsWith(`${key}=`))
    ?.slice(key.length + 1);
}

const describeExecuted = PWSH === undefined ? describe.skip : describe;

describeExecuted("the Windows installer, executed", () => {
  it("parses as PowerShell", () => {
    const script = renderWindowsInstallScript(SITE_URL, AGENT_RELEASE);
    const check = spawnSync(
      PWSH ?? "pwsh",
      [
        "-NoProfile",
        "-Command",
        "$null = [ScriptBlock]::Create([Console]::In.ReadToEnd()); Write-Output 'ok'",
      ],
      { input: script, encoding: "utf8" },
    );
    expect(check.status, check.stderr).toBe(0);
  });

  it("installs the immutable release asset this deployment pins", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "new agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    publishRegistration(sandbox);

    const result = run(sandbox, ["-Role", "worker", "-Token", "rcreg_test", "-Name", "win-01"]);
    expect(result.status, result.stdout + result.stderr).toBe(0);
    expect(agentMarker(sandbox)).toBe("// new agent");
    expect(result.stdout).toContain("the checksum pinned by this EraInfra deployment");
    expect(readLog(sandbox.requestLog)).toContain(
      `https://github.com/${TEST_REPO}/releases/download/v1.4.2/erainfra-agent-1.4.2.tar.gz`,
    );
    expect(readLog(sandbox.npmLog)).toContain("ci --omit=dev --no-audit --no-fund");
  });

  // The whole point of KEY=value over JSON: two readers on two platforms parse it with a prefix
  // match, and this file is the contract between the installer, start-agent.ps1 and rc.ps1.
  it("writes install-meta as KEY=value with the keys the POSIX installer writes", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "meta agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    publishRegistration(sandbox);

    expect(run(sandbox, ["-Role", "worker", "-Token", "rcreg_test"]).status).toBe(0);
    const meta = readFileSync(path.join(sandbox.rcHome, "install-meta"), "utf8");
    expect(
      meta
        .trimEnd()
        .split("\n")
        .map((line) => line.split("=")[0]),
    ).toEqual(["SITE_URL", "NODE_BIN", "MACHINE_NAME", "SERVICE_KIND", "AGENT_VERSION"]);
    expect(meta).not.toContain("{");
    expect(metaField(sandbox, "SITE_URL")).toBe(SITE_URL);
    expect(metaField(sandbox, "AGENT_VERSION")).toBe("1.4.2");
    expect(metaField(sandbox, "SERVICE_KIND")).toBe("schtask");
    expect(metaField(sandbox, "MACHINE_NAME")).toBe("WIN-TEST-01");
  });

  it("registers this machine as a Windows x64 Worker and locks the credential down", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "registering agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    publishRegistration(sandbox);

    expect(run(sandbox, ["-Role", "worker", "-Token", "rcreg_test"]).status).toBe(0);
    const body = readLog(sandbox.requestLog)
      .split("\n")
      .find((line) => line.startsWith("BODY "));
    expect(body).toBeDefined();
    expect(JSON.parse((body ?? "").slice(5))).toMatchObject({
      registrationToken: "rcreg_test",
      os: "win",
      arch: "x86_64",
      cpus: 8,
    });
    const env = readFileSync(path.join(sandbox.rcHome, "agent", ".env"), "utf8");
    expect(env).toContain(`MACHINE_TOKEN=${MACHINE_TOKEN}`);
    // SIDs, not localised account names, and inheritance broken before the grant.
    expect(readLog(sandbox.icaclsLog)).toMatch(/\/inheritance:r/);
    expect(readLog(sandbox.icaclsLog)).toMatch(/\*S-1-5-18:\(OI\)\(CI\)\(F\)/);
  });

  // The loudest test in this file. A digest that does not match must stop the install dead, before
  // the running agent is touched, and say so in a way an operator cannot miss.
  it("refuses a mismatched digest loudly, and installs nothing", () => {
    const sandbox = createWinSandbox(CURRENT);
    publishRelease(sandbox, CURRENT, "tampered agent", { digestOverride: "f".repeat(64) });
    publishRegistration(sandbox);
    seedExistingInstall(sandbox, "1.3.0", "old agent");

    const result = run(sandbox, ["-Role", "worker", "-Token", "rcreg_test"]);
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain("checksum verification failed");
    expect(result.stdout).toContain("Nothing was installed");
    expect(result.stdout).toContain("f".repeat(64));
    // Untouched: the old agent is still there, still on the bytes it was installed with.
    expect(agentMarker(sandbox)).toBe("// old agent");
    expect(existsSync(path.join(sandbox.rcHome, "agent.previous"))).toBe(false);
    expect(readLog(sandbox.npmLog)).toBe("");
    expect(readLog(sandbox.serviceLog)).toBe("");
  });

  // An archive the release vouches for, but this deployment's pin does not. That is the trust root,
  // and it is the case a plain checksum check would wave through.
  it("rejects an archive that the release vouches for but this deployment does not", () => {
    const sandbox = createWinSandbox(CURRENT);
    publishRelease(sandbox, CURRENT, "unpinned agent");
    repin(sandbox, { ...CURRENT, sha256: "d".repeat(64) });
    publishRegistration(sandbox);
    seedExistingInstall(sandbox, "1.3.0", "old agent");

    const result = run(sandbox, ["-Role", "worker", "-Token", "rcreg_test"]);
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain(
      "does not match the checksum pinned by this EraInfra deployment",
    );
    expect(result.stdout).toContain("Nothing was installed");
    expect(agentMarker(sandbox)).toBe("// old agent");
  });

  it("keeps the replaced installation so a bad release can be recovered", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "new agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    seedExistingInstall(sandbox, "1.3.0", "old agent");

    expect(run(sandbox, ["-Role", "worker", "-Update"]).status).toBe(0);
    expect(agentMarker(sandbox)).toBe("// new agent");
    expect(agentMarker(sandbox, "agent.previous")).toBe("// old agent");
  });

  it("rolls back to the previous agent when the new one never connects", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "broken agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    seedExistingInstall(sandbox, "1.3.0", "old agent");

    const result = run(sandbox, ["-Role", "worker", "-Update"], { connect: false });
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain("rolled back to the previous installation");
    expect(agentMarker(sandbox)).toBe("// old agent");
    expect(metaField(sandbox, "AGENT_VERSION")).toBe("1.3.0");
  });

  it("carries the machine credentials across the replacement", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "new agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    seedExistingInstall(sandbox, "1.3.0", "old agent");

    expect(run(sandbox, ["-Role", "worker", "-Update"]).status).toBe(0);
    expect(readFileSync(path.join(sandbox.rcHome, "agent", ".env"), "utf8")).toContain(
      `MACHINE_TOKEN=${MACHINE_TOKEN}`,
    );
    expect(metaField(sandbox, "MACHINE_NAME")).toBe("seeded-machine");
  });

  it("refuses an update when no machine is registered yet", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "new agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });

    const result = run(sandbox, ["-Role", "worker", "-Update"]);
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain("No existing EraInfra registration was found");
  });

  it("refuses a historical release without an independently supplied checksum", () => {
    const sandbox = createWinSandbox(CURRENT);
    publishRelease(sandbox, OLDER, "older agent");
    seedExistingInstall(sandbox, "1.4.2", "current agent");

    const result = run(sandbox, ["-Role", "worker", "-Update", "-Version", "v1.3.0"]);
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain("requires -Sha256");
    expect(agentMarker(sandbox)).toBe("// current agent");
  });

  it("installs an older version when the operator supplies its independent checksum", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, OLDER, "older agent");
    seedExistingInstall(sandbox, "1.4.2", "current agent");

    const result = run(sandbox, [
      "-Role",
      "worker",
      "-Update",
      "-Version",
      "v1.3.0",
      "-Sha256",
      published.sha256,
    ]);
    expect(result.status, result.stdout + result.stderr).toBe(0);
    expect(agentMarker(sandbox)).toBe("// older agent");
  });

  it("refuses the retired Node flags on a Worker", () => {
    const sandbox = createWinSandbox(CURRENT);
    for (const flag of ["-Hub", "-Source", "-Install"]) {
      const args = flag === "-Install" ? [flag] : [flag, "wss://h/agent"];
      const worker = run(sandbox, ["-Role", "worker", "-Token", "t", ...args]);
      expect(worker.status, flag).not.toBe(0);
      expect(worker.stdout).toContain(`${flag} belonged to the retired Windows Node role`);
    }
    expect(readLog(sandbox.requestLog)).toBe("");
  });

  // The Windows Node role ran only in Hub mode. A command written for it, with or without -Role,
  // fails with the reason and touches nothing.
  it("refuses the Node role, with or without -Role, and says why", () => {
    const sandbox = createWinSandbox(CURRENT);
    for (const args of [
      ["-Token", "t", "-Hub", "wss://h/agent", "-Install"],
      ["-Role", "node", "-Token", "t"],
    ]) {
      const result = run(sandbox, args);
      expect(result.status, args.join(" ")).not.toBe(0);
      expect(result.stdout).toContain(
        "The Windows Node role ran only in Hub mode, which retired on 2026-11-08.",
      );
      expect(result.stdout).toContain("/install --role node");
    }
    expect(readLog(sandbox.requestLog)).toBe("");
    expect(existsSync(path.join(sandbox.home, ".portless"))).toBe(false);
  });

  it("refuses malformed flag values before it touches the network", () => {
    const sandbox = createWinSandbox(CURRENT);
    for (const [args, message] of [
      [["-Slots", "0"], "-Slots must be a positive integer"],
      [["-Slots", "two"], "-Slots must be a positive integer"],
      [["-Version", "latest"], "-Version must be a release version"],
      [["-Sha256", "NOTHEX"], "-Sha256 must be a 64-character lowercase hex digest"],
    ] as const) {
      const result = run(sandbox, ["-Role", "worker", "-Token", "rcreg_test", ...args]);
      expect(result.status, args.join(" ")).not.toBe(0);
      expect(result.stdout).toContain(message);
    }
    expect(readLog(sandbox.requestLog)).toBe("");
  });

  it("refuses an unknown role", () => {
    const sandbox = createWinSandbox(CURRENT);
    const result = run(sandbox, ["-Role", "controller", "-Token", "t"]);
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain("Unknown -Role: controller");
  });

  it("refuses a host whose architecture no Windows image targets", () => {
    const sandbox = createWinSandbox(CURRENT);
    const result = run(sandbox, ["-Role", "worker", "-Token", "t"], { arch: "ARM64" });
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain("onboards x64 Windows Workers only");
  });

  it("leaves the running agent in place when dependency installation fails", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "new agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    seedExistingInstall(sandbox, "1.3.0", "old agent");

    const result = run(sandbox, ["-Role", "worker", "-Update"], { npmFails: true });
    expect(result.status).not.toBe(0);
    expect(agentMarker(sandbox)).toBe("// old agent");
  });

  // The Node-runtime answer, executed: a host with no Node gets the official Node 22 build for
  // win-x64, checked against nodejs.org's own SHASUMS256.txt, before anything runs it.
  it.each([
    ["has none", undefined],
    ["has one older than the Agent supports", { version: "20.9.0", npm: true }],
    ["has one without npm", { version: "22.9.0", npm: false }],
  ])("installs a checksum-verified Node.js runtime on a host that %s", (_case, host) => {
    const sandbox = createWinSandbox(CURRENT, { withNode: host !== undefined });
    if (host !== undefined) {
      const stub = NODE_STUB.replaceAll("22.0.0", host.version).replace(
        "agent stub running",
        "host Node.js running",
      );
      expect(stub).toContain(`node: '${host.version}'`);
      expect(stub).toContain("host Node.js running");
      writeExecutable(path.join(sandbox.root, "bin", "node.exe"), stub);
      if (!host.npm) rmSync(path.join(sandbox.root, "bin", "npm.cmd"));
    }
    const published = publishRelease(sandbox, CURRENT, "runtime-less host");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    publishRegistration(sandbox);

    // The shape nodejs.org publishes: a directory that unzips to node-v22.<x>-win-x64\node.exe.
    // On POSIX, pack with `zip` rather than `Compress-Archive`: PowerShell's Compress-Archive
    // stores Unix entries as 0644, so Expand-Archive extracts non-executable stubs and pwsh on
    // macOS falls back to UseShellExecute (/usr/bin/open) instead of running them.
    const nodeStage = path.join(sandbox.fixtures, "node-v22.23.2-win-x64");
    mkdirSync(nodeStage, { recursive: true });
    writeExecutable(path.join(nodeStage, "node.exe"), NODE_STUB);
    writeExecutable(path.join(nodeStage, "npm.cmd"), NPM_STUB);
    const nodeZip = path.join(sandbox.fixtures, "node-v22.23.2-win-x64.zip");
    const zip =
      process.platform === "win32"
        ? spawnSync(PWSH ?? "pwsh", [
            "-NoProfile",
            "-Command",
            `Compress-Archive -Path '${nodeStage}' -DestinationPath '${nodeZip}' -Force`,
          ])
        : spawnSync("zip", ["-q", "-r", nodeZip, path.basename(nodeStage)], {
            cwd: path.dirname(nodeStage),
          });
    expect(zip.status, zip.stderr?.toString()).toBe(0);

    const nodeSha = createHash("sha256").update(readFileSync(nodeZip)).digest("hex");
    const shasums = path.join(sandbox.fixtures, "SHASUMS256.txt");
    writeFileSync(
      shasums,
      `${"9".repeat(64)}  node-v22.23.2-darwin-x64.tar.gz\n${nodeSha}  node-v22.23.2-win-x64.zip\n`,
    );
    route(sandbox, "https://nodejs.org/dist/latest-v22.x/SHASUMS256.txt", shasums);
    route(sandbox, "https://nodejs.org/dist/latest-v22.x/node-v22.23.2-win-x64.zip", nodeZip);

    const result = run(sandbox, ["-Role", "worker", "-Token", "rcreg_test"]);
    expect(result.status, result.stdout + result.stderr).toBe(0);
    expect(result.stdout).toContain("Installing the latest official Node.js 22 release");
    const extractedNode = path.join(sandbox.rcHome, "node", "node.exe");
    const extractedNpm = path.join(sandbox.rcHome, "node", "npm.cmd");
    expect(existsSync(extractedNode)).toBe(true);
    expect(existsSync(extractedNpm)).toBe(true);
    if (process.platform !== "win32") {
      expect(statSync(extractedNode).mode & 0o111).not.toBe(0);
      expect(statSync(extractedNpm).mode & 0o111).not.toBe(0);
    }
    expect(metaField(sandbox, "NODE_BIN")).toBe(extractedNode);
    // Prove both extracted stubs actually ran rather than exiting 0 via a desktop file opener.
    expect(readLog(sandbox.npmLog)).toContain("ci --omit=dev --no-audit --no-fund");
    expect(existsSync(path.join(sandbox.rcHome, "agent", "node_modules", ".installed"))).toBe(true);
    expect(readLog(sandbox.serviceLog)).not.toContain("launcher failed");
    const agentLog = readFileSync(path.join(sandbox.rcHome, "agent.log"), "utf8");
    expect(agentLog).toContain("agent stub running");
    expect(agentLog).toContain(path.join(sandbox.rcHome, "agent", "dist", "index.js"));

    // A subsequent update reuses the bundled node.exe and invokes it with -p and --version.
    const readinessFile = path.join(sandbox.readinessDir, "current.json");
    writeFileSync(readinessFile, JSON.stringify({ now: CONTROL_PLANE_NOW, profiles: [] }));
    route(sandbox, `${SITE_URL}/agents/readiness`, readinessFile);
    const reuse = run(sandbox, ["-Role", "worker", "-Update"]);
    expect(reuse.status, reuse.stdout + reuse.stderr).toBe(0);
    expect(reuse.stdout).toContain(`Using Node.js v22.0.0 at ${extractedNode}.`);
    expect(readLog(sandbox.npmLog).trim().split("\n")).toHaveLength(2);
  });

  it("refuses a Node.js runtime whose bytes do not match nodejs.org's own checksum", () => {
    const sandbox = createWinSandbox(CURRENT, { withNode: false });
    const published = publishRelease(sandbox, CURRENT, "runtime-less host");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });

    const nodeZip = path.join(sandbox.fixtures, "node-v22.23.2-win-x64.zip");
    writeFileSync(nodeZip, "not really a zip");
    const shasums = path.join(sandbox.fixtures, "SHASUMS256.txt");
    writeFileSync(shasums, `${"e".repeat(64)}  node-v22.23.2-win-x64.zip\n`);
    route(sandbox, "https://nodejs.org/dist/latest-v22.x/SHASUMS256.txt", shasums);
    route(sandbox, "https://nodejs.org/dist/latest-v22.x/node-v22.23.2-win-x64.zip", nodeZip);

    const result = run(sandbox, ["-Role", "worker", "-Token", "rcreg_test"]);
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain("The Node.js archive checksum verification failed");
    expect(result.stdout).toContain("Nothing was installed");
    expect(existsSync(path.join(sandbox.rcHome, "node"))).toBe(false);
  });

  it("writes a launcher and a CLI that both read install-meta, and both parse", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "new agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    publishRegistration(sandbox);
    expect(run(sandbox, ["-Role", "worker", "-Token", "rcreg_test"]).status).toBe(0);

    for (const generated of [
      path.join(sandbox.rcHome, "start-agent.ps1"),
      path.join(sandbox.rcHome, "bin", "rc.ps1"),
    ]) {
      const body = readFileSync(generated, "utf8");
      expect(body).toContain("install-meta");
      const parse = spawnSync(
        PWSH ?? "pwsh",
        [
          "-NoProfile",
          "-Command",
          "$null = [ScriptBlock]::Create([Console]::In.ReadToEnd()); Write-Output 'ok'",
        ],
        { input: body, encoding: "utf8" },
      );
      expect(parse.status, `${generated}: ${parse.stderr}`).toBe(0);
    }
    expect(readLog(sandbox.serviceLog)).toContain("register erainfra-action-runner-agent");
    // The task runs as DOMAIN\user; a lost backslash once made it "WIN-TEST-01rcbuilder".
    expect(readLog(sandbox.serviceLog)).toContain("principal WIN-TEST-01\\rcbuilder Interactive");
    expect(readLog(sandbox.serviceLog)).not.toContain("launcher failed");
    // Both service kinds have to produce one agent.log, because that is the file rc.ps1 reads and
    // the file the connection wait quotes back. A Scheduled Task redirects nothing at all, so the
    // launcher owns the redirect, and running it is the only way to prove the redirect works.
    const agentLog = readFileSync(path.join(sandbox.rcHome, "agent.log"), "utf8");
    expect(agentLog).toContain("agent stub running");
    expect(agentLog).toContain(path.join(sandbox.rcHome, "agent", "dist", "index.js"));
  });

  // The CLI reads the same KEY=value metadata the installer wrote, under the same stubs. Running it
  // is the only way to catch the shape of bug a parse cannot: `-Version` forwarded by ARRAY splat
  // binds positionally, so `update -Version v1.2.3` would put the flag name in -Token and go on.
  it("ships an rc.ps1 that reads install-meta and forwards update flags by name", () => {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "new agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    publishRegistration(sandbox);
    expect(
      run(sandbox, ["-Role", "worker", "-Token", "rcreg_test", "-Name", "win-01"]).status,
    ).toBe(0);

    const rcCli = path.join(sandbox.rcHome, "bin", "rc.ps1");
    const status = run(sandbox, ["status"], { script: rcCli });
    expect(status.status, status.stdout + status.stderr).toBe(0);
    expect(status.stdout).toContain("Machine: win-01");
    expect(status.stdout).toContain("Agent: 1.4.2");
    expect(status.stdout).toContain("Status: running");

    const cli = readFileSync(rcCli, "utf8");
    expect(cli).toMatch(/\$forward = @\{ Role = "worker"; Update = \$true \}/);
    expect(cli).toMatch(/if \(\$ReadyTimeout\) \{ \$forward\["ReadyTimeout"\] = \$ReadyTimeout \}/);
    expect(cli).toMatch(/& \$installer @forward/);
    expect(cli).not.toMatch(/@Rest/);
    expect(cli).not.toMatch(/ValueFromRemainingArguments/);
  });
});

// The same cases `installScript.test.ts` runs against the bash installer's --update.
describeExecuted("the Windows installer's update health check", { timeout: 120_000 }, () => {
  const SMALL = "erainfra-4vcpu-windows-2022";
  const LARGE = "erainfra-16vcpu-windows-2022";
  const BEFORE: ProfileReadiness[] = [
    { profile: SMALL, state: "ready", checkedAt: CONTROL_PLANE_NOW - 60_000, failedChecks: [] },
    { profile: LARGE, state: "ready", checkedAt: CONTROL_PLANE_NOW - 60_000, failedChecks: [] },
    {
      profile: "rc-windows-e2e",
      state: "failed",
      checkedAt: CONTROL_PLANE_NOW - 60_000,
      failedChecks: ["image-release: not pinned"],
    },
  ];
  const fresh = (
    profile: string,
    state: ProfileReadiness["state"],
    checkedAt = REPORTED_AFTER_RESTART,
  ): ProfileReadiness => ({ profile, state, checkedAt, failedChecks: [] });
  const restored = (profile: string, state: ProfileReadiness["state"]) =>
    fresh(profile, state, REPORTED_AFTER_ROLLBACK);

  function updateFrom(before: ProfileReadiness[] | null) {
    const sandbox = createWinSandbox(CURRENT);
    const published = publishRelease(sandbox, CURRENT, "new agent");
    repin(sandbox, { ...CURRENT, sha256: published.sha256 });
    seedExistingInstall(sandbox, OLDER.version, "older agent", before);
    // The restored agent reports every Profile ready again unless a test says otherwise.
    readinessAfterStart(sandbox, OLDER.version, [
      restored(SMALL, "ready"),
      restored(LARGE, "ready"),
    ]);
    return sandbox;
  }

  function starts(sandbox: WinSandbox) {
    return readLog(sandbox.serviceLog)
      .split("\n")
      .filter((line) => line.startsWith("start "));
  }

  function expectRolledBack(sandbox: WinSandbox) {
    expect(agentMarker(sandbox)).toBe("// older agent");
    expect(metaField(sandbox, "AGENT_VERSION")).toBe(OLDER.version);
    expect(existsSync(path.join(sandbox.rcHome, "agent.previous"))).toBe(false);
    // Started twice: the new agent, then the restored one.
    expect(starts(sandbox)).toHaveLength(2);
  }

  it("rolls back an update whose new Agent reports a ready Profile degraded", () => {
    const sandbox = updateFrom(BEFORE);
    readinessAfterStart(sandbox, CURRENT.version, [
      fresh(SMALL, "ready"),
      {
        ...fresh(LARGE, "degraded"),
        failedChecks: ["hyperv-switch: no external VM switch"],
        detail: "no external VM switch",
      },
      fresh("rc-windows-e2e", "failed"),
    ]);

    const result = run(sandbox, ["-Role", "worker", "-Update"]);
    const output = result.stdout + result.stderr;
    expect(result.status, output).not.toBe(0);
    expect(output).toContain(`Ready before the update: ${SMALL}, ${LARGE}.`);
    expect(output).toContain(
      `Agent 1.4.2 failed the update health check: Profile ${LARGE} reported degraded: hyperv-switch: no external VM switch`,
    );
    expect(output).toContain("Rolled back to 1.3.0, which reports every Profile ready again.");
    expectRolledBack(sandbox);
  });

  it("keeps an update whose new Agent reports every ready Profile ready again", () => {
    const sandbox = updateFrom(BEFORE);
    readinessAfterStart(sandbox, CURRENT.version, [
      fresh(SMALL, "ready"),
      fresh(LARGE, "ready"),
      // Failed before the update, so it is not the new Agent's to fix.
      fresh("rc-windows-e2e", "failed"),
    ]);

    const result = run(sandbox, ["-Role", "worker", "-Update"]);
    expect(result.status, result.stdout + result.stderr).toBe(0);
    expect(result.stdout).toContain(
      "Waiting up to 900 seconds for the 2 Profile(s) that were ready before the update to report ready again (-ReadyTimeout).",
    );
    expect(result.stdout).toContain(
      "2 Profile(s) that were ready before the update are ready again",
    );
    expect(agentMarker(sandbox)).toBe("// new agent");
    expect(agentMarker(sandbox, "agent.previous")).toBe("// older agent");
    expect(metaField(sandbox, "AGENT_VERSION")).toBe(CURRENT.version);
    expect(starts(sandbox)).toHaveLength(1);
  });

  it("rolls back an update whose Profile is still preparing at the deadline", () => {
    const sandbox = updateFrom(BEFORE);
    readinessAfterStart(sandbox, CURRENT.version, [
      fresh(SMALL, "ready"),
      { ...fresh(LARGE, "preparing"), detail: "Checking hyperv and preparing the parent VHDX" },
    ]);

    const result = run(sandbox, ["-Role", "worker", "-Update", "-ReadyTimeout", "2"]);
    expect(result.status, result.stdout + result.stderr).not.toBe(0);
    expect(result.stdout).toContain(
      `Waiting for Profile ${LARGE}; it last reported preparing: Checking hyperv`,
    );
    expect(result.stdout).toContain(
      `Profile ${LARGE} did not report ready within 2 seconds; it last reported preparing: Checking hyperv`,
    );
    expectRolledBack(sandbox);
  });

  it("does not count a ready report from before the restart", () => {
    const sandbox = updateFrom(BEFORE);
    // The control plane never hears from the new Agent: it still holds the old reports.

    const result = run(sandbox, ["-Role", "worker", "-Update", "-ReadyTimeout", "2"]);
    expect(result.status, result.stdout + result.stderr).not.toBe(0);
    expect(result.stdout).toContain(
      `Profile ${SMALL} did not report ready within 2 seconds; it has not reported since the Agent restarted`,
    );
    expectRolledBack(sandbox);
  });

  it("says so when the restored Agent does not report ready either", () => {
    const sandbox = updateFrom(BEFORE);
    readinessAfterStart(sandbox, CURRENT.version, [
      fresh(SMALL, "degraded"),
      fresh(LARGE, "ready"),
    ]);
    readinessAfterStart(sandbox, OLDER.version, [
      restored(SMALL, "degraded"),
      restored(LARGE, "ready"),
    ]);

    const result = run(sandbox, ["-Role", "worker", "-Update", "-ReadyTimeout", "2"]);
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain(`Profile ${SMALL} reported degraded`);
    expect(result.stdout).toContain("Rolled back to 1.3.0, but it has not reported ready either");
    expectRolledBack(sandbox);
  });

  it("keeps an update on a Worker that had no ready Profile, as before", () => {
    const sandbox = updateFrom([BEFORE[2]]);
    readinessAfterStart(sandbox, CURRENT.version, [fresh("rc-windows-e2e", "degraded")]);

    const result = run(sandbox, ["-Role", "worker", "-Update"]);
    expect(result.status, result.stdout + result.stderr).toBe(0);
    expect(result.stdout).toContain("EraInfra 1.4.2 is connected. Dashboard:");
    expect(result.stdout).not.toContain("Waiting up to");
    expect(agentMarker(sandbox)).toBe("// new agent");
  });

  it("leaves the running agent in place when it cannot read readiness before the update", () => {
    const sandbox = updateFrom(null);

    const result = run(sandbox, ["-Role", "worker", "-Update"]);
    expect(result.status).not.toBe(0);
    expect(result.stdout).toContain(
      `Could not read this Worker's Profile readiness from ${SITE_URL}/agents/readiness; the running agent was left in place`,
    );
    expect(agentMarker(sandbox)).toBe("// older agent");
    expect(existsSync(path.join(sandbox.rcHome, "agent.previous"))).toBe(false);
    expect(readLog(sandbox.serviceLog)).toBe("");
  });

  it("rejects a deadline that is not a positive number of seconds", () => {
    const sandbox = updateFrom(BEFORE);
    for (const value of ["0", "ten", "-5", "1234567890"]) {
      const result = run(sandbox, ["-Role", "worker", "-Update", "-ReadyTimeout", value]);
      expect(result.status).not.toBe(0);
      expect(result.stdout).toContain("-ReadyTimeout must be a positive number of seconds");
    }
    expect(agentMarker(sandbox)).toBe("// older agent");
    expect(readLog(sandbox.requestLog)).toBe("");
  });

  it("sends the machine token as a bearer header, and prints it nowhere", () => {
    const sandbox = updateFrom(BEFORE);
    readinessAfterStart(sandbox, CURRENT.version, [fresh(SMALL, "ready"), fresh(LARGE, "ready")]);

    const result = run(sandbox, ["-Role", "worker", "-Update"]);
    expect(result.status, result.stdout + result.stderr).toBe(0);
    const requests = readLog(sandbox.requestLog).split("\n");
    const readiness = requests.flatMap((line, index) =>
      line === `${SITE_URL}/agents/readiness` ? [requests[index + 1]] : [],
    );
    expect(readiness.length).toBeGreaterThanOrEqual(2);
    for (const header of readiness) expect(header).toBe(`AUTHORIZATION Bearer ${MACHINE_TOKEN}`);
    expect(result.stdout + result.stderr).not.toContain(MACHINE_TOKEN);
  });
});

/**
 * PSScriptAnalyzer is not a repository dependency either, so these skip when it is absent rather
 * than pretending the script was linted. The 5.1 profile is the load-bearing one: `pwsh` on this
 * machine is PowerShell 7, and it will happily parse syntax Windows PowerShell rejects.
 */
const describeAnalyzer = PWSH === undefined ? describe.skip : describe;

// The 5.1 compatibility pass loads every command profile first: about 17 s alone on a laptop, and
// past the 30 s default while `pnpm check` runs every package's tests at once.
describeAnalyzer("PSScriptAnalyzer", { timeout: 120_000 }, () => {
  function analyze(command: string) {
    const result = spawnSync(PWSH ?? "pwsh", ["-NoProfile", "-Command", command], {
      encoding: "utf8",
    });
    return result;
  }

  // describe.skip still runs this body to collect, so the probe has to be guarded too or a
  // machine without pwsh fails the whole file at collection instead of skipping it.
  const hasAnalyzer =
    PWSH !== undefined &&
    analyze(
      "if (Get-Module -ListAvailable PSScriptAnalyzer) { 'yes' } else { 'no' }",
    ).stdout.trim() === "yes";

  function scriptFile() {
    const root = mkdtempSync(path.join(tmpdir(), "erainfra-win-lint-"));
    sandboxes.push(root);
    const file = path.join(root, "install.ps1");
    writeFileSync(file, renderWindowsInstallScript(SITE_URL, AGENT_RELEASE));
    return file;
  }

  // Write-Host is this script's user interface, not a leaked debug statement, and the two
  // Start-/Stop-Agent helpers are private to a script rather than exported from a module — so
  // ShouldProcess would only add -WhatIf to something nothing pipes into. Everything else is a
  // finding this installer has to answer for.
  it.skipIf(!hasAnalyzer)("reports nothing outside the two documented exclusions", () => {
    const file = scriptFile();
    const result = analyze(
      `Import-Module PSScriptAnalyzer; $r = Invoke-ScriptAnalyzer -Path '${file}' -Severity Error,Warning -ExcludeRule PSAvoidUsingWriteHost,PSUseShouldProcessForStateChangingFunctions; if ($r) { $r | Format-List } else { Write-Output 'CLEAN' }`,
    );
    expect(result.stdout.trim(), result.stdout).toBe("CLEAN");
  });

  it.skipIf(!hasAnalyzer)("uses no syntax or cmdlet Windows PowerShell 5.1 lacks", () => {
    const file = scriptFile();
    const result = analyze(
      `Import-Module PSScriptAnalyzer
       $profiles = Get-ChildItem "$((Get-Module -ListAvailable PSScriptAnalyzer | Select-Object -First 1).ModuleBase)/compatibility_profiles" -Filter '*_5.1.*_framework.json' |
         Select-Object -ExpandProperty BaseName
       if (-not $profiles) { Write-Output 'NO PROFILE'; exit 0 }
       $settings = @{
         IncludeRules = @('PSUseCompatibleSyntax', 'PSUseCompatibleCommands')
         Rules = @{
           PSUseCompatibleSyntax = @{ Enable = $true; TargetVersions = @('5.1') }
           PSUseCompatibleCommands = @{ Enable = $true; TargetProfiles = @($profiles[0]) }
         }
       }
       $r = Invoke-ScriptAnalyzer -Path '${file}' -Settings $settings
       if ($r) { $r | Format-List } else { Write-Output 'CLEAN' }`,
    );
    expect(result.stdout.trim(), result.stdout).toBe("CLEAN");
  });
});
