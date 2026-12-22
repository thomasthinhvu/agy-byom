'use strict';
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { spawnSync } = require('node:child_process');

const BEGIN = '# >>> agy-byom PATH >>>';
const END = '# <<< agy-byom PATH <<<';

const normalize = (p, platform) => {
  const n = path.normalize(p).replace(/[\\/]+$/, '');
  return platform === 'win32' ? n.toLowerCase() : n;
};

function onPath(pathVar, dir, platform) {
  const sep = platform === 'win32' ? ';' : ':';
  return (pathVar || '').split(sep).some((p) => p && normalize(p, platform) === normalize(dir, platform));
}

// Shell startup files that get the PATH line, by the user's login shell.
function rcTargets(shell, home, exists = fs.existsSync) {
  const name = path.basename(shell || '');
  if (name === 'fish') return [{ file: path.join(home, '.config', 'fish', 'conf.d', 'agy-byom-path.fish'), fish: true }];
  if (name === 'zsh') return [{ file: path.join(home, '.zshrc') }];
  if (name === 'bash') {
    const login = ['.bash_profile', '.bash_login', '.profile'].find((f) => exists(path.join(home, f))) || '.profile';
    return [{ file: path.join(home, '.bashrc') }, { file: path.join(home, login) }];
  }
  return [{ file: path.join(home, '.profile') }];
}

function block(binDir, home, fish) {
  const shown = binDir.startsWith(home + path.sep) ? `$HOME${binDir.slice(home.length)}` : binDir;
  const line = fish ? `fish_add_path "${shown}"` : `export PATH="${shown}:$PATH"`;
  return `${BEGIN}\n${line}\n${END}\n`;
}

const WIN_SCRIPT = [
  '$d = $Env:AGY_BYOM_NEWDIR',
  "$p = [Environment]::GetEnvironmentVariable('Path','User')",
  "if ($null -eq $p) { $p = '' }",
  "$has = ($p -split ';') | Where-Object { $_.TrimEnd('\\') -ieq $d.TrimEnd('\\') }",
  "if ($has) { 'already' } else { $n = if ($p) { $p.TrimEnd(';') + ';' + $d } else { $d }; [Environment]::SetEnvironmentVariable('Path', $n, 'User'); 'added' }",
].join('; ');

// Puts binDir on the user's PATH for future terminals. It never touches the
// running process and never edits a file twice. Set AGY_BYOM_NO_MODIFY_PATH=1
// to opt out.
function ensureOnPath({ platform, vars, binDir, home = os.homedir(), spawn = spawnSync, fsx = fs }) {
  if (vars.AGY_BYOM_NO_MODIFY_PATH === '1') return { status: 'skipped', detail: 'AGY_BYOM_NO_MODIFY_PATH=1' };
  if (onPath(vars.PATH, binDir, platform)) return { status: 'already' };

  if (platform === 'win32') {
    const r = spawn('powershell', ['-NoProfile', '-NonInteractive', '-Command', WIN_SCRIPT], {
      env: { ...vars, AGY_BYOM_NEWDIR: binDir },
      encoding: 'utf8',
    });
    if (r.error || r.status !== 0) return { status: 'failed', detail: (r.error && r.error.message) || String(r.stderr || '').trim() };
    return { status: String(r.stdout).includes('already') ? 'already' : 'added', detail: 'your user PATH' };
  }

  const touched = [];
  try {
    for (const t of rcTargets(vars.SHELL, home, fsx.existsSync)) {
      let cur = '';
      try {
        cur = fsx.readFileSync(t.file, 'utf8');
      } catch {
        /* new file */
      }
      if (cur.includes(BEGIN)) continue;
      fsx.mkdirSync(path.dirname(t.file), { recursive: true });
      fsx.appendFileSync(t.file, `${cur && !cur.endsWith('\n') ? '\n' : ''}\n${block(binDir, home, t.fish)}`);
      touched.push(t.file);
    }
  } catch (err) {
    return { status: 'failed', detail: err.message };
  }
  return touched.length ? { status: 'added', detail: touched.join(', ') } : { status: 'already', detail: 'shell startup files' };
}

module.exports = { ensureOnPath, onPath, rcTargets, block, BEGIN, END };
