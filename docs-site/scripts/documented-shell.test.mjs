import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import {
  chmodSync,
  closeSync,
  cpSync,
  existsSync,
  mkdirSync,
  mkdtempSync,
  openSync,
  readdirSync,
  readFileSync,
  readlinkSync,
  realpathSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from 'node:fs';
import path from 'node:path';
import test, { after } from 'node:test';
import { fileURLToPath } from 'node:url';

const repoRoot = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '../..');
const firstTaskExamples = path.join(repoRoot, 'docs/examples/first-task');

function extractShellBlocks(relPath) {
  const doc = readFileSync(path.join(repoRoot, relPath), 'utf8');
  return [...doc.matchAll(/```sh\n([\s\S]*?)\n```/g)].map((match) => match[1]);
}

// Parse the one-shot CLI flag set registered by cmd/evener so documented
// command-line blocks fail if a flag name drifts from the Go CLI.
function loadRegisteredCLIFlags() {
  const flags = new Map([
    ['version', { isBool: true }],
    ['help', { isBool: true }],
    ['h', { isBool: true }],
  ]);
  for (const rel of ['cmd/evener/launch_flags.go', 'cmd/evener/main.go']) {
    const src = readFileSync(path.join(repoRoot, rel), 'utf8');
    for (const m of src.matchAll(/\bfs\.(String|Bool|Int|Duration)\(\s*"([^"]+)"/g)) {
      flags.set(m[2], { isBool: m[1] === 'Bool' });
    }
    for (const m of src.matchAll(/\bfs\.Var\(\s*[^,]+,\s*"([^"]+)"/g)) {
      flags.set(m[1], { isBool: false });
    }
  }
  return flags;
}

function parseCLIInvocation(argv, registeredFlags) {
  const parsedFlags = new Map();
  const positionals = [];
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === '--') {
      positionals.push(...argv.slice(i + 1));
      break;
    }
    if (!arg.startsWith('-')) {
      positionals.push(...argv.slice(i));
      break;
    }
    const stripped = arg.replace(/^--?/, '');
    const eqIndex = stripped.indexOf('=');
    const name = eqIndex >= 0 ? stripped.slice(0, eqIndex) : stripped;
    const spec = registeredFlags.get(name);
    assert.ok(spec, `unregistered evener CLI flag: ${arg}`);
    if (eqIndex >= 0) {
      parsedFlags.set(name, stripped.slice(eqIndex + 1));
    } else if (spec.isBool) {
      parsedFlags.set(name, true);
    } else {
      assert.ok(i + 1 < argv.length, `missing value for flag: ${arg}`);
      parsedFlags.set(name, argv[i + 1]);
      i += 1;
    }
  }
  return { flags: parsedFlags, positionals };
}

const registeredCLIFlags = loadRegisteredCLIFlags();
const dailyBlocks = extractShellBlocks('docs/daily-work.md');
assert.ok(dailyBlocks.length >= 1);
const [dailyContinuationBlock] = dailyBlocks;

const gettingStartedBlocks = extractShellBlocks('docs/getting-started.md');
const practiceSetupBlock = gettingStartedBlocks.find((b) => b.includes('evener-first-task'));
const gettingStartedCLIBlock = gettingStartedBlocks.find((b) => b.includes('--sandbox'));
assert.ok(practiceSetupBlock);
assert.ok(gettingStartedCLIBlock);

const fixtureParent = realpathSync(
  mkdtempSync(
    path.join(
      process.env.EVENER_SCRATCH_DIR || process.env.TMPDIR || '/tmp',
      'documented-shell-fixtures-',
    ),
  ),
);
after(() => rmSync(fixtureParent, { recursive: true, force: true }));

function createProbeBin(t, root, dropPrivileges) {
  // Only the nonsecret probe directory must be reachable after dropping uid.
  // Keep workspace, HOME and logs under private scratch, whose ancestors may be 0700.
  const bin = dropPrivileges
    ? realpathSync(mkdtempSync('/tmp/evener-docs-probe-'))
    : path.join(root, 'bin');
  if (dropPrivileges) {
    t.after(() => rmSync(bin, { recursive: true, force: true }));
    chmodSync(bin, 0o755);
  } else {
    mkdirSync(bin);
  }
  const evener = path.join(bin, 'evener');
  writeFileSync(
    evener,
    '#!/bin/sh\nprintf "%s\\0%s\\0" "$PWD" "$#" >&4\nfor arg in "$@"; do printf "%s\\0" "$arg" >&4; done\n',
  );
  chmodSync(evener, 0o755);
  return bin;
}

function decodeAgentCalls(buf) {
  if (buf.length === 0) return [];
  const parts = buf.toString('utf8').split('\0');
  assert.equal(parts.pop(), '');
  const calls = [];
  for (let i = 0; i < parts.length; ) {
    const cwd = parts[i];
    const argc = Number(parts[i + 1]);
    const args = parts.slice(i + 2, i + 2 + argc);
    calls.push({ cwd, args });
    i += 2 + argc;
  }
  return calls;
}

function runDailyContinuation(t, { unwritable = false, parent = fixtureParent } = {}) {
  const root = realpathSync(mkdtempSync(path.join(parent, 'daily-work-')));
  const caller = path.join(root, 'caller');
  mkdirSync(caller);
  t.after(() => {
    if (unwritable) chmodSync(caller, 0o755);
    rmSync(root, { recursive: true, force: true });
  });
  const credentials = unwritable && process.getuid() === 0 ? { uid: 65534, gid: 65534 } : {};
  const bin = createProbeBin(t, root, credentials.uid !== undefined);
  const callsPath = path.join(root, 'calls');
  const callerAfterPath = path.join(root, 'caller-after');
  const env = Object.fromEntries(
    Object.entries(process.env).filter(([name]) => !name.startsWith('GIT_')),
  );
  mkdirSync(path.join(root, 'home'));
  Object.assign(env, {
    HOME: path.join(root, 'home'),
    XDG_CONFIG_HOME: path.join(root, 'home'),
    GIT_CONFIG_NOSYSTEM: '1',
    GIT_CONFIG_GLOBAL: '/dev/null',
    GIT_CEILING_DIRECTORIES: root,
    PATH: `${bin}:${env.PATH}`,
  });
  if (unwritable) chmodSync(caller, 0o555);
  const callerAfterFD = openSync(callerAfterPath, 'w', 0o600);
  const callsFD = openSync(callsPath, 'w', 0o600);
  const stdio = ['ignore', 'pipe', 'pipe', callerAfterFD, callsFD];
  let probeBytes = 0;
  let result;
  try {
    if (unwritable) {
      const check = spawnSync('/bin/sh', ['-c', 'id -u && evener --fixture-probe'], {
        cwd: caller,
        env,
        encoding: 'utf8',
        stdio,
        ...credentials,
      });
      assert.ifError(check.error);
      assert.equal(check.status, 0, check.stderr);
      assert.equal(check.stdout.trim(), String(credentials.uid ?? process.getuid()));
      const probeBuf = readFileSync(callsPath);
      probeBytes = probeBuf.length;
      assert.deepEqual(decodeAgentCalls(probeBuf), [{ cwd: caller, args: ['--fixture-probe'] }]);
    }
    result = spawnSync(
      '/bin/sh',
      ['-e', '-c', `${dailyContinuationBlock}\nblock_status=$?\nprintf '%s' "$PWD" >&3\nexit "$block_status"`],
      { cwd: caller, env, encoding: 'utf8', stdio, ...credentials },
    );
  } finally {
    closeSync(callerAfterFD);
    closeSync(callsFD);
  }
  assert.ifError(result.error);
  const agentCalls = decodeAgentCalls(readFileSync(callsPath).subarray(probeBytes));
  return {
    status: result.status,
    stderr: result.stderr,
    caller,
    callerCwd: readFileSync(callerAfterPath, 'utf8'),
    entries: readdirSync(caller),
    agentCalls,
  };
}

function runPracticeSetup(
  t,
  {
    collision,
    collisionName = 'evener-first-task',
    failGit = false,
    parent = fixtureParent,
    block = practiceSetupBlock,
  } = {},
) {
  const root = realpathSync(mkdtempSync(path.join(parent, 'practice-setup-')));
  const caller = path.join(root, 'caller');
  mkdirSync(caller);
  t.after(() => {
    if (collision === 'unwritable') chmodSync(caller, 0o755);
    rmSync(root, { recursive: true, force: true });
  });
  const docsDir = path.join(caller, 'evener-docs');
  const workspace = path.join(caller, 'evener-first-task');
  const collidedPath = path.join(caller, collisionName);
  const target = path.join(root, 'target');
  if (collision === 'directory') {
    mkdirSync(collidedPath);
    writeFileSync(path.join(collidedPath, 'keep'), Buffer.from([0, 13, 255]));
  }
  if (collision === 'file') writeFileSync(collidedPath, Buffer.from([0, 13, 255]));
  if (collision === 'symlink') {
    mkdirSync(target);
    writeFileSync(path.join(target, 'keep'), Buffer.from([0, 13, 255]));
    symlinkSync(target, collidedPath);
  }
  if (collision === 'dangling') symlinkSync(path.join(root, 'absent'), collidedPath);

  const credentials =
    collision === 'unwritable' && process.getuid() === 0 ? { uid: 65534, gid: 65534 } : {};
  const bin = createProbeBin(t, root, credentials.uid !== undefined);
  const realGitRes = spawnSync('/bin/sh', ['-c', 'command -v git'], { encoding: 'utf8' });
  assert.equal(realGitRes.status, 0);
  const realGit = realGitRes.stdout.trim();
  const gitCallsPath = path.join(root, 'git-calls');
  const callerAfterPath = path.join(root, 'caller-after');
  const callsPath = path.join(root, 'calls');

  // Keep practice-project tests completely offline: serve `git clone ... evener-docs`
  // from the local checkout's docs/examples/first-task while delegating every
  // other git command to the real git binary (unless failGit tests init failure).
  const gitShim = path.join(bin, 'git');
  writeFileSync(
    gitShim,
    `#!/bin/sh
printf '%s\\t%s\\n' "$PWD" "$1" >&5
if [ "$1" = "clone" ]; then
  url_ok=0
  dest=""
  for arg in "$@"; do
    if [ "$arg" = "https://github.com/prime-radiant-inc/evener.git" ]; then
      url_ok=1
    fi
    dest="$arg"
  done
  if [ "$url_ok" != "1" ] || [ "$dest" = "https://github.com/prime-radiant-inc/evener.git" ]; then
    echo "unexpected clone arguments: $*" >&2
    exit 128
  fi
  mkdir -p "$dest/docs/examples/first-task"
  cp "${firstTaskExamples}/README.md" "${firstTaskExamples}/receipt.py" "${firstTaskExamples}/check.py" "$dest/docs/examples/first-task/"
  exit 0
fi
if [ "${failGit ? '1' : '0'}" = "1" ] && [ "$1" = "init" ]; then
  exit 41
fi
exec "${realGit}" "$@"
`,
  );
  chmodSync(gitShim, 0o755);

  const env = Object.fromEntries(
    Object.entries(process.env).filter(([name]) => !name.startsWith('GIT_')),
  );
  mkdirSync(path.join(root, 'home'));
  Object.assign(env, {
    HOME: path.join(root, 'home'),
    XDG_CONFIG_HOME: path.join(root, 'home'),
    GIT_CONFIG_NOSYSTEM: '1',
    GIT_CONFIG_GLOBAL: '/dev/null',
    GIT_CEILING_DIRECTORIES: root,
    PATH: `${bin}:${env.PATH}`,
  });
  if (collision === 'unwritable') chmodSync(caller, 0o555);

  const callerAfterFD = openSync(callerAfterPath, 'w', 0o600);
  const callsFD = openSync(callsPath, 'w', 0o600);
  const gitCallsFD = openSync(gitCallsPath, 'w', 0o600);
  const stdio = ['ignore', 'pipe', 'pipe', callerAfterFD, callsFD, gitCallsFD];
  let result;
  try {
    if (collision === 'unwritable') {
      const check = spawnSync('/bin/sh', ['-c', 'id -u && evener --fixture-probe'], {
        cwd: caller,
        env,
        encoding: 'utf8',
        stdio,
        ...credentials,
      });
      assert.ifError(check.error);
      assert.equal(check.status, 0, check.stderr);
      assert.equal(check.stdout.trim(), String(credentials.uid ?? process.getuid()));
      assert.deepEqual(decodeAgentCalls(readFileSync(callsPath)), [
        { cwd: caller, args: ['--fixture-probe'] },
      ]);
    }
    result = spawnSync(
      '/bin/sh',
      ['-c', `${block}\nblock_status=$?\nprintf '%s' "$PWD" >&3\nexit "$block_status"`],
      { cwd: caller, env, encoding: 'utf8', stdio, ...credentials },
    );
  } finally {
    closeSync(callerAfterFD);
    closeSync(callsFD);
    closeSync(gitCallsFD);
  }
  assert.ifError(result.error);

  const gitRoots = [];
  const realGitEnv = { ...env, PATH: process.env.PATH };
  for (const directory of [caller, workspace]) {
    if (!existsSync(directory)) continue;
    const top = spawnSync(realGit, ['-C', directory, 'rev-parse', '--show-toplevel'], {
      env: realGitEnv,
      encoding: 'utf8',
    });
    assert.ifError(top.error);
    if (top.status !== 0) continue;
    const gitDir = spawnSync(realGit, ['-C', directory, 'rev-parse', '--absolute-git-dir'], {
      env: realGitEnv,
      encoding: 'utf8',
    });
    assert.equal(gitDir.status, 0, gitDir.stderr);
    gitRoots.push({ top: top.stdout.trim(), gitDir: gitDir.stdout.trim() });
  }

  let committedFiles = [];
  if (gitRoots.some((r) => r.top === workspace)) {
    const tree = spawnSync(realGit, ['-C', workspace, 'ls-tree', '--name-only', 'HEAD'], {
      env: realGitEnv,
      encoding: 'utf8',
    });
    if (tree.status === 0) {
      committedFiles = tree.stdout.trim().split('\n').filter(Boolean).sort();
    }
  }

  let preserved = null;
  if (collision === 'directory') preserved = readFileSync(path.join(collidedPath, 'keep'));
  if (collision === 'file') preserved = readFileSync(collidedPath);
  if (collision === 'symlink') {
    preserved = {
      link: readlinkSync(collidedPath),
      bytes: readFileSync(path.join(target, 'keep')),
    };
  }
  if (collision === 'dangling') preserved = readlinkSync(collidedPath);

  return {
    status: result.status,
    stdout: result.stdout,
    stderr: result.stderr,
    caller,
    callerCwd: readFileSync(callerAfterPath, 'utf8'),
    entries: readdirSync(caller).sort(),
    docsDir,
    workspace,
    collidedPath,
    root,
    gitRoots,
    committedFiles,
    gitCalls: readFileSync(gitCallsPath, 'utf8'),
    preserved,
  };
}

test('daily-work CLI continuation runs registered flags and preserves project state', (t) => {
  const r = runDailyContinuation(t);
  assert.equal(r.status, 0, r.stderr);
  assert.equal(r.callerCwd, r.caller);
  assert.deepEqual(r.entries, []);
  assert.equal(r.agentCalls.length, 3);
  for (const call of r.agentCalls) {
    assert.equal(call.cwd, r.caller);
  }

  const first = parseCLIInvocation(r.agentCalls[0].args, registeredCLIFlags);
  assert.equal(first.flags.get('model'), 'provider/model');
  assert.equal(first.positionals.length, 1);
  assert.ok(first.positionals[0].length > 0);

  const second = parseCLIInvocation(r.agentCalls[1].args, registeredCLIFlags);
  assert.equal(second.flags.get('list-sessions'), true);
  assert.deepEqual(second.positionals, []);

  const third = parseCLIInvocation(r.agentCalls[2].args, registeredCLIFlags);
  assert.equal(third.flags.get('resume'), 'SESSION_ID');
  assert.equal(third.positionals.length, 1);
  assert.ok(third.positionals[0].length > 0);
});

test('daily-work CLI continuation resolves physical paths from a symlinked parent and writes nothing in an unwritable directory', (t) => {
  const outer = mkdtempSync(path.join(fixtureParent, 'aliased-daily-'));
  t.after(() => rmSync(outer, { recursive: true, force: true }));
  const physical = path.join(outer, 'physical');
  const alias = path.join(outer, 'alias');
  mkdirSync(physical);
  symlinkSync(physical, alias, 'dir');

  const aliased = runDailyContinuation(t, { parent: alias });
  assert.equal(aliased.status, 0, aliased.stderr);
  assert.equal(aliased.callerCwd, aliased.caller);
  assert.equal(aliased.agentCalls[0].cwd, aliased.caller);

  const unwritable = runDailyContinuation(t, { unwritable: true });
  assert.equal(unwritable.status, 0, unwritable.stderr);
  assert.equal(unwritable.callerCwd, unwritable.caller);
  assert.deepEqual(unwritable.entries, []);
  assert.equal(unwritable.agentCalls.length, 3);
});

test('getting-started practice workspace initializes git in its own directory and reproduces the fixture failure', (t) => {
  const outer = mkdtempSync(path.join(fixtureParent, 'aliased-practice-'));
  t.after(() => rmSync(outer, { recursive: true, force: true }));
  const physical = path.join(outer, 'physical');
  const alias = path.join(outer, 'alias');
  mkdirSync(physical);
  symlinkSync(physical, alias, 'dir');

  const r = runPracticeSetup(t, { parent: alias });
  // `python3 check.py` returns exit status 1 for the unfixed quantity bug
  // (distinct from 2 for a missing script or 127 for a missing interpreter).
  assert.equal(r.status, 1, r.stderr);
  assert.equal(r.callerCwd, r.workspace);
  assert.deepEqual(r.entries, ['evener-docs', 'evener-first-task']);
  assert.deepEqual(r.gitRoots, [{ top: r.workspace, gitDir: path.join(r.workspace, '.git') }]);
  assert.deepEqual(r.committedFiles, ['README.md', 'check.py', 'receipt.py']);
  const printedLines = r.stdout.trim().split('\n');
  assert.ok(printedLines.includes(r.workspace));

  const wrongURL = runPracticeSetup(t, {
    block: practiceSetupBlock.replace(
      'https://github.com/prime-radiant-inc/evener.git',
      'https://github.com/prime-radiant-inc/wrong.git',
    ),
  });
  assert.equal(wrongURL.status, 128);
  assert.deepEqual(wrongURL.gitRoots, []);

  const wrongScript = runPracticeSetup(t, {
    block: practiceSetupBlock.replace('python3 check.py', 'python3 missing-check.py'),
  });
  assert.equal(wrongScript.status, 2);
});

for (const collisionName of ['evener-docs', 'evener-first-task']) {
  for (const collision of ['directory', 'file', 'symlink', 'dangling']) {
    test(`practice setup preserves colliding ${collisionName} (${collision}) and does not run git`, (t) => {
      const r = runPracticeSetup(t, { collision, collisionName });
      assert.notEqual(r.status, 0);
      assert.equal(r.gitCalls, '');
      assert.deepEqual(r.gitRoots, []);
      assert.deepEqual(r.entries, [collisionName]);
      assert.equal(r.callerCwd, r.caller);
      if (collision === 'directory' || collision === 'file') {
        assert.deepEqual(r.preserved, Buffer.from([0, 13, 255]));
      }
      if (collision === 'symlink') {
        assert.deepEqual(r.preserved, {
          link: path.join(r.root, 'target'),
          bytes: Buffer.from([0, 13, 255]),
        });
      }
      if (collision === 'dangling') {
        assert.equal(r.preserved, path.join(r.root, 'absent'));
        assert.equal(existsSync(r.preserved), false);
      }
    });
  }
}

test('practice setup aborts cleanly on an unwritable parent directory', (t) => {
  const r = runPracticeSetup(t, { collision: 'unwritable' });
  assert.notEqual(r.status, 0, r.stderr);
  assert.equal(r.gitCalls, '');
  assert.deepEqual(r.gitRoots, []);
  assert.deepEqual(r.entries, []);
  assert.equal(existsSync(r.docsDir), false);
  assert.equal(existsSync(r.workspace), false);
  assert.equal(r.callerCwd, r.caller);
});

test('practice setup stops when git init fails', (t) => {
  const r = runPracticeSetup(t, { failGit: true });
  assert.equal(r.status, 41, r.stderr);
  assert.equal(r.stdout, '');
  assert.equal(r.gitCalls, `${r.caller}\tclone\n${r.workspace}\tinit\n`);
  assert.deepEqual(r.gitRoots, []);
  assert.equal(r.callerCwd, r.workspace);
});

test('getting-started CLI block passes registered flags and a non-empty prompt', (t) => {
  const root = realpathSync(mkdtempSync(path.join(fixtureParent, 'getting-started-cli-')));
  const workspace = path.join(root, 'evener-first-task');
  mkdirSync(workspace);
  cpSync(firstTaskExamples, workspace, { recursive: true });
  t.after(() => rmSync(root, { recursive: true, force: true }));

  const bin = createProbeBin(t, root, false);
  const callsPath = path.join(root, 'calls');
  const callsFD = openSync(callsPath, 'w', 0o600);
  let result;
  try {
    result = spawnSync('/bin/sh', ['-e', '-c', gettingStartedCLIBlock], {
      cwd: workspace,
      env: { ...process.env, PATH: `${bin}:${process.env.PATH}` },
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe', 'ignore', callsFD],
    });
  } finally {
    closeSync(callsFD);
  }
  assert.ifError(result.error);
  assert.equal(result.status, 0, result.stderr);

  const calls = decodeAgentCalls(readFileSync(callsPath));
  assert.equal(calls.length, 1);
  assert.equal(calls[0].cwd, workspace);
  const parsed = parseCLIInvocation(calls[0].args, registeredCLIFlags);
  assert.equal(parsed.flags.get('model'), 'provider/model');
  assert.equal(parsed.flags.get('timeout'), '2m');
  assert.equal(parsed.flags.get('max-rounds'), '8');
  assert.equal(parsed.flags.get('sandbox'), 'workspace-write');
  assert.equal(parsed.positionals.length, 1);
  assert.ok(parsed.positionals[0].trim().length > 0);
});
