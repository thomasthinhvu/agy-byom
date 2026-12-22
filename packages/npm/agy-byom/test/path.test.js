'use strict';
const test = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { ensureOnPath, onPath, BEGIN } = require('../lib/path');

// The Linux/macOS branch splits PATH on ':' and builds POSIX paths, so its tests
// only make sense on a POSIX host. The Windows branch has its own test below.
const posixOnly = { skip: process.platform === 'win32' && 'POSIX-only code path' };

function tmpHome() {
  return fs.mkdtempSync(path.join(os.tmpdir(), 'agy-path-'));
}

test('onPath matches the directory exactly, ignoring a trailing slash and Windows case', () => {
  assert.equal(onPath('/usr/bin:/home/a/.local/bin/', '/home/a/.local/bin', 'linux'), true);
  assert.equal(onPath('/usr/bin:/home/a/.local/binx', '/home/a/.local/bin', 'linux'), false);
  assert.equal(onPath('C:\\Windows;C:\\Users\\A\\agy-byom\\bin', 'c:\\users\\a\\AGY-BYOM\\bin', 'win32'), true);
  assert.equal(onPath('', '/x', 'linux'), false);
});

test('already on PATH: nothing is written', posixOnly, () => {
  const home = tmpHome();
  const bin = path.join(home, '.local', 'bin');
  const r = ensureOnPath({ platform: 'linux', vars: { PATH: `/usr/bin:${bin}`, SHELL: '/bin/bash' }, binDir: bin, home });
  assert.equal(r.status, 'already');
  assert.equal(fs.existsSync(path.join(home, '.bashrc')), false);
});

test('bash: adds one marked block to .bashrc and the login file, and is idempotent', posixOnly, () => {
  const home = tmpHome();
  fs.writeFileSync(path.join(home, '.bash_profile'), 'echo hi'); // no trailing newline
  const bin = path.join(home, '.local', 'bin');
  const vars = { PATH: '/usr/bin', SHELL: '/bin/bash' };
  const r1 = ensureOnPath({ platform: 'linux', vars, binDir: bin, home });
  assert.equal(r1.status, 'added');
  const rc = fs.readFileSync(path.join(home, '.bashrc'), 'utf8');
  assert.match(rc, /export PATH="\$HOME\/\.local\/bin:\$PATH"/);
  const login = fs.readFileSync(path.join(home, '.bash_profile'), 'utf8');
  assert.ok(login.startsWith('echo hi\n'), 'existing content is kept and separated');
  assert.equal(login.split(BEGIN).length - 1, 1);
  assert.equal(fs.existsSync(path.join(home, '.profile')), false, 'only the first login file is used');

  const r2 = ensureOnPath({ platform: 'linux', vars, binDir: bin, home });
  assert.equal(r2.status, 'already');
  assert.equal(fs.readFileSync(path.join(home, '.bashrc'), 'utf8'), rc, 'second run changes nothing');
});

test('zsh, fish and unknown shells use their own file', posixOnly, () => {
  const run = (shell) => {
    const home = tmpHome();
    const r = ensureOnPath({ platform: 'darwin', vars: { PATH: '/usr/bin', SHELL: shell }, binDir: path.join(home, '.local', 'bin'), home });
    return { home, r };
  };
  let { home, r } = run('/bin/zsh');
  assert.equal(r.status, 'added');
  assert.ok(fs.readFileSync(path.join(home, '.zshrc'), 'utf8').includes(BEGIN));
  ({ home, r } = run('/usr/bin/fish'));
  const fish = fs.readFileSync(path.join(home, '.config', 'fish', 'conf.d', 'agy-byom-path.fish'), 'utf8');
  assert.match(fish, /fish_add_path "\$HOME\/\.local\/bin"/);
  ({ home, r } = run(undefined));
  assert.ok(fs.readFileSync(path.join(home, '.profile'), 'utf8').includes(BEGIN));
});

test('opt-out and failures are reported, not thrown', () => {
  const home = tmpHome();
  const bin = path.join(home, 'bin');
  assert.equal(ensureOnPath({ platform: 'linux', vars: { PATH: '', AGY_BYOM_NO_MODIFY_PATH: '1' }, binDir: bin, home }).status, 'skipped');
  const fsx = { ...fs, appendFileSync() { throw new Error('read-only file system'); } };
  const r = ensureOnPath({ platform: 'linux', vars: { PATH: '', SHELL: '/bin/bash' }, binDir: bin, home, fsx });
  assert.equal(r.status, 'failed');
  assert.match(r.detail, /read-only/);
});

test('windows: asks PowerShell to update the user PATH with the directory passed as a variable', () => {
  let seen;
  const spawn = (cmd, args, opts) => {
    seen = { cmd, args, opts };
    return { status: 0, stdout: 'added\n' };
  };
  const dir = 'C:\\Users\\A\\AppData\\Local\\agy-byom\\bin';
  const r = ensureOnPath({ platform: 'win32', vars: { PATH: 'C:\\Windows' }, binDir: dir, spawn });
  assert.equal(r.status, 'added');
  assert.equal(seen.cmd, 'powershell');
  const childVars = seen.opts['env'];
  assert.equal(childVars.AGY_BYOM_NEWDIR, dir);
  assert.ok(!seen.args.join(' ').includes(dir), 'the path is never spliced into the script text');
  assert.equal(ensureOnPath({ platform: 'win32', vars: { PATH: 'C:\\Windows' }, binDir: dir, spawn: () => ({ status: 0, stdout: 'already' }) }).status, 'already');
  assert.equal(ensureOnPath({ platform: 'win32', vars: { PATH: '' }, binDir: dir, spawn: () => ({ status: 1, stderr: 'denied' }) }).status, 'failed');
});
